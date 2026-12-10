package services

import (
	"context"
	"errors"
	"log"
	"sync"
	"time"

	"github.com/meet-when/meet-when/internal/models"
	"github.com/meet-when/meet-when/internal/repository"
)

// calendarSyncNotifier is the notification dependency of CalendarSyncService.
// *EmailService satisfies it; tests can substitute a recorder.
type calendarSyncNotifier interface {
	SendCalendarSyncFailed(ctx context.Context, host *models.Host, calendarName, errMsg string)
	SendCalendarAccessNotGranted(ctx context.Context, host *models.Host, calendarName string)
}

// CalendarSyncService handles background calendar synchronization
type CalendarSyncService struct {
	calendar     *CalendarService
	email        calendarSyncNotifier
	repos        *repository.Repositories
	interval     time.Duration
	relistEvery  time.Duration
	stopCh       chan struct{}
	wg           sync.WaitGroup
	lastRelisted map[string]time.Time // connection ID -> last refreshed-list time
	// transientFailures counts consecutive transient sync failures per
	// connection ID; transientAlertAfter is the count that triggers an alert.
	transientFailures   map[string]int
	transientAlertAfter int
	// scopeRelistBackoff is how long re-listing is paused for a connection
	// whose grant lacks calendar read access; relistNotBefore holds the
	// per-connection resume time. An entry also marks the connection as
	// scope-blocked (not synced) until a re-list succeeds or the connection
	// is seen no longer failed in the DB (repaired by a reconnect).
	scopeRelistBackoff time.Duration
	relistNotBefore    map[string]time.Time
	// now is the clock; tests replace it to move time forward.
	now func() time.Time
	mu  sync.Mutex
}

// NewCalendarSyncService creates a new calendar sync service
func NewCalendarSyncService(calendar *CalendarService, email *EmailService, repos *repository.Repositories) *CalendarSyncService {
	return &CalendarSyncService{
		calendar:     calendar,
		email:        email,
		repos:        repos,
		interval:     15 * time.Minute, // Busy-times sync every 15 minutes
		relistEvery:  60 * time.Minute, // Re-enumerate provider calendar lists hourly
		stopCh:       make(chan struct{}),
		lastRelisted: make(map[string]time.Time),
		// 3 cycles x 15 minutes: matches the outage message below.
		transientFailures:   make(map[string]int),
		transientAlertAfter: 3,
		scopeRelistBackoff:  24 * time.Hour,
		relistNotBefore:     make(map[string]time.Time),
		now:                 time.Now,
	}
}

// Start begins the background calendar sync loop
func (s *CalendarSyncService) Start() {
	s.wg.Add(1)
	go s.run()
	log.Printf("[CALENDAR_SYNC] Service started, syncing every %v (relist every %v)", s.interval, s.relistEvery)
}

// Stop stops the background calendar sync loop
func (s *CalendarSyncService) Stop() {
	close(s.stopCh)
	s.wg.Wait()
	log.Printf("[CALENDAR_SYNC] Service stopped")
}

func (s *CalendarSyncService) run() {
	defer s.wg.Done()

	// Run immediately on startup
	s.syncAllCalendars()

	ticker := time.NewTicker(s.interval)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			s.syncAllCalendars()
		case <-s.stopCh:
			return
		}
	}
}

// syncAllCalendars fetches all calendar connections and syncs each one
func (s *CalendarSyncService) syncAllCalendars() {
	ctx, cancel := s.cycleContext()
	defer cancel()

	connections, err := s.calendar.GetAllCalendars(ctx)
	if err != nil {
		log.Printf("[CALENDAR_SYNC] Error fetching calendars: %v", err)
		return
	}

	s.pruneState(connections)

	if len(connections) == 0 {
		return
	}

	log.Printf("[CALENDAR_SYNC] Syncing %d connection(s)", len(connections))

	successCount := 0
	failCount := 0
	transientCount := 0

	for _, conn := range connections {
		if ctx.Err() != nil {
			log.Printf("[CALENDAR_SYNC] Stopping mid-cycle: %v", ctx.Err())
			break
		}
		// A scope-blocked connection that is no longer failed in the DB was
		// repaired by a reconnect: drop the block so it re-lists and syncs now.
		if conn.SyncStatus != models.CalendarSyncStatusFailed {
			s.clearScopeBlock(conn.ID)
		}

		// Periodically re-list calendars to pick up additions/removals at the
		// provider. The list-fetch is rate-limited per connection.
		relisted := false
		if s.shouldRelist(conn.ID) {
			_, err := s.calendar.RefreshConnectionCalendarList(ctx, conn.HostID, conn.ID)
			if errors.Is(err, ErrCalendarScope) {
				s.handleScopeFailure(ctx, conn, err)
				failCount++
				continue
			}
			// A provider outage during the re-list counts toward the
			// transient threshold; syncing now would judge the connection on
			// a list that could not be refreshed (e.g. as having no calendars).
			if errors.Is(err, ErrCalendarTransient) {
				s.handleTransientFailure(ctx, conn, err)
				transientCount++
				continue
			}
			if err != nil {
				log.Printf("[CALENDAR_SYNC] re-list failed for connection %s: %v", conn.ID, err)
			} else {
				s.markRelisted(conn.ID)
				relisted = true
			}
		}

		// A connection without calendar access stays failed until a re-list
		// succeeds; syncing its stale calendars could flip it to synced and
		// re-email the host at the next scope failure.
		if !relisted && s.scopeBlocked(conn.ID) {
			failCount++
			continue
		}

		err := s.syncCalendar(ctx, conn)
		if errors.Is(err, ErrCalendarTransient) {
			transientCount++
		} else if err != nil {
			failCount++
			log.Printf("[CALENDAR_SYNC] Failed to sync connection %s (%s): %v", conn.ID, conn.Name, err)
		} else {
			successCount++
		}
	}

	log.Printf("[CALENDAR_SYNC] Sync complete: %d succeeded, %d failed, %d transient", successCount, failCount, transientCount)
}

// cycleContext returns the context for one sync cycle: it allows token
// refresh retries and is cancelled when Stop is called, so a retry backoff
// does not hold up shutdown.
func (s *CalendarSyncService) cycleContext() (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(withTokenRetry(context.Background()))
	go func() {
		select {
		case <-s.stopCh:
			cancel()
		case <-ctx.Done():
		}
	}()
	return ctx, cancel
}

// syncCalendar syncs a single calendar connection (i.e. all its
// provider_calendars) and detects failure transitions.
func (s *CalendarSyncService) syncCalendar(ctx context.Context, conn *models.CalendarConnection) error {
	previousStatus := conn.SyncStatus

	err := s.calendar.RefreshCalendarSync(ctx, conn.HostID, conn.ID)

	if errors.Is(err, ErrCalendarTransient) {
		s.handleTransientFailure(ctx, conn, err)
		return err
	}
	s.resetTransientFailures(conn.ID)

	// Detect transition to failed state: send one-time email notification
	if err != nil && becameFailed(conn, previousStatus, err) {
		s.notifySyncFailure(ctx, conn, err)
	}

	return err
}

// becameFailed reports whether syncErr is a new failure for conn, whose
// status before this cycle was previousStatus, so the host should be told.
// A Google access failure is new unless conn was already access-blocked: a
// connection failed for another reason (e.g. an outage alert) still gets the
// access email. Any other failure is new only if conn was not failed.
func becameFailed(conn *models.CalendarConnection, previousStatus models.CalendarSyncStatus, syncErr error) bool {
	if isGoogleAccessFailure(conn, syncErr) {
		return !CalendarAccessNotGranted(conn)
	}
	return previousStatus != models.CalendarSyncStatusFailed
}

// isGoogleAccessFailure reports whether syncErr means MeetWhen cannot read
// the calendars of conn, a Google connection: the grant lacks calendar read
// access or the account lists no calendars.
func isGoogleAccessFailure(conn *models.CalendarConnection, syncErr error) bool {
	return conn.Provider == models.CalendarProviderGoogle &&
		(errors.Is(syncErr, ErrCalendarScope) || errors.Is(syncErr, ErrCalendarNoCalendars))
}

// handleTransientFailure counts a transient failure and, once the
// connection has been unreachable for transientAlertAfter consecutive
// cycles, marks it failed and notifies the host. Both are gated on the status
// loaded from the DB this cycle, so the alert is sent once per outage, not
// again after a restart, and never replaces an existing failure.
func (s *CalendarSyncService) handleTransientFailure(ctx context.Context, conn *models.CalendarConnection, err error) {
	n := s.incrementTransientFailures(conn.ID)
	log.Printf("[CALENDAR_SYNC] TRANSIENT failure %d/%d for connection %s: %v", n, s.transientAlertAfter, conn.ID, err)
	// A connection already failed (e.g. revoked auth) keeps its more
	// specific error; the host has been told about it already.
	if n != s.transientAlertAfter || conn.SyncStatus == models.CalendarSyncStatusFailed {
		return
	}
	msg := transientOutageMessage(conn.Provider)
	if uerr := s.calendar.UpdateSyncStatus(ctx, conn.ID, models.CalendarSyncStatusFailed, msg); uerr != nil {
		log.Printf("[CALENDAR_SYNC] Could not mark connection %s failed after prolonged outage: %v", conn.ID, uerr)
	}
	s.notifyHost(ctx, conn, msg)
}

// handleScopeFailure marks a connection whose grant lacks calendar read
// access failed, notifies the host once and pauses re-listing it for
// scopeRelistBackoff.
//
// The email is gated on the row loaded from the DB this cycle: it is sent
// when the connection becomes access-blocked (including from another failure,
// e.g. an outage alert) and not when it already was, so repeated cycles and
// restarts do not re-send. A manual Refresh that hit the same 403 has already
// written the access-not-granted status (the dashboard banner shows at once),
// so the following cycle sends no email; that is accepted.
func (s *CalendarSyncService) handleScopeFailure(ctx context.Context, conn *models.CalendarConnection, err error) {
	log.Printf("[CALENDAR_SYNC] calendar access not granted for connection %s, pausing re-list for %v: %v", conn.ID, s.scopeRelistBackoff, err)
	if uerr := s.calendar.UpdateSyncStatus(ctx, conn.ID, models.CalendarSyncStatusFailed, ScopeNotGrantedMessage); uerr != nil {
		log.Printf("[CALENDAR_SYNC] Could not mark connection %s failed after scope error: %v", conn.ID, uerr)
	}
	if !CalendarAccessNotGranted(conn) {
		s.notifyAccessNotGranted(ctx, conn)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.relistNotBefore[conn.ID] = s.now().Add(s.scopeRelistBackoff)
}

// transientOutageMessage is the host-facing message for a connection whose
// provider has been unreachable for transientAlertAfter cycles.
func transientOutageMessage(provider models.CalendarProvider) string {
	if provider == models.CalendarProviderGoogle {
		return "Google Calendar has been unreachable for 45+ minutes; we will keep retrying."
	}
	return "Your calendar server has been unreachable for 45+ minutes; we will keep retrying."
}

// pruneState forgets per-connection state for connections that no longer
// exist, so the maps do not grow with every deleted connection.
func (s *CalendarSyncService) pruneState(connections []*models.CalendarConnection) {
	live := make(map[string]struct{}, len(connections))
	for _, c := range connections {
		live[c.ID] = struct{}{}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	deleteKeysNotIn(s.transientFailures, live)
	deleteKeysNotIn(s.relistNotBefore, live)
	deleteKeysNotIn(s.lastRelisted, live)
}

func deleteKeysNotIn[V any](m map[string]V, keep map[string]struct{}) {
	for k := range m {
		if _, ok := keep[k]; !ok {
			delete(m, k)
		}
	}
}

func (s *CalendarSyncService) incrementTransientFailures(connectionID string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.transientFailures[connectionID]++
	return s.transientFailures[connectionID]
}

func (s *CalendarSyncService) resetTransientFailures(connectionID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.transientFailures, connectionID)
}

// shouldRelist reports whether this connection's calendar list is due for
// re-enumeration.
func (s *CalendarSyncService) shouldRelist(connectionID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.now().Before(s.relistNotBefore[connectionID]) {
		return false
	}
	last, ok := s.lastRelisted[connectionID]
	if !ok {
		return true
	}
	return s.now().Sub(last) >= s.relistEvery
}

// markRelisted records a successful re-list, which also clears any scope
// failure state for the connection.
func (s *CalendarSyncService) markRelisted(connectionID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lastRelisted[connectionID] = s.now()
	delete(s.relistNotBefore, connectionID)
}

// clearScopeBlock forgets a connection's scope failure and its last re-list
// time, so the next shouldRelist check is due at once. A no-op for
// connections that are not scope-blocked.
func (s *CalendarSyncService) clearScopeBlock(connectionID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.relistNotBefore[connectionID]; !ok {
		return
	}
	delete(s.relistNotBefore, connectionID)
	delete(s.lastRelisted, connectionID)
}

// scopeBlocked reports whether the connection's last re-list failed for lack
// of calendar access and no re-list has succeeded since.
func (s *CalendarSyncService) scopeBlocked(connectionID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.relistNotBefore[connectionID]
	return ok
}

// notifySyncFailure sends a one-time email to the host when a calendar
// transitions to failed. A Google connection that cannot read calendars gets
// the access-not-granted email; other failures get the generic sync-failed
// one.
func (s *CalendarSyncService) notifySyncFailure(ctx context.Context, cal *models.CalendarConnection, syncErr error) {
	if isGoogleAccessFailure(cal, syncErr) {
		s.notifyAccessNotGranted(ctx, cal)
		return
	}
	errMsg := syncErr.Error()
	switch {
	case errors.Is(syncErr, ErrCalendarAuth):
		errMsg = "Authentication expired. Please reconnect your calendar."
	case errors.Is(syncErr, ErrCalendarNoCalendars):
		errMsg = noCalendarsMessage(cal.Provider)
	}
	s.notifyHost(ctx, cal, errMsg)
}

// notifyHost emails the connection's host that its calendar sync failed.
func (s *CalendarSyncService) notifyHost(ctx context.Context, cal *models.CalendarConnection, errMsg string) {
	if host := s.hostToNotify(ctx, cal); host != nil {
		s.email.SendCalendarSyncFailed(ctx, host, cal.Name, errMsg)
	}
}

// notifyAccessNotGranted emails the connection's host that MeetWhen cannot
// see their calendars, and how to fix it.
func (s *CalendarSyncService) notifyAccessNotGranted(ctx context.Context, cal *models.CalendarConnection) {
	if host := s.hostToNotify(ctx, cal); host != nil {
		s.email.SendCalendarAccessNotGranted(ctx, host, cal.Name)
	}
}

// hostToNotify loads the connection's host for a failure notification,
// returning nil (and logging) if it cannot be loaded.
func (s *CalendarSyncService) hostToNotify(ctx context.Context, cal *models.CalendarConnection) *models.Host {
	host, err := s.repos.Host.GetByID(ctx, cal.HostID)
	if err != nil || host == nil {
		log.Printf("[CALENDAR_SYNC] Could not load host %s for sync failure notification: %v", cal.HostID, err)
		return nil
	}
	log.Printf("[CALENDAR_SYNC] Calendar %s (%s) transitioned to failed for host %s, sending notification", cal.ID, cal.Name, host.Email)
	return host
}
