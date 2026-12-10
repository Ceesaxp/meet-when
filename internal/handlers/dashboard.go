package handlers

import (
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/meet-when/meet-when/internal/middleware"
	"github.com/meet-when/meet-when/internal/models"
	"github.com/meet-when/meet-when/internal/services"
)

// DashboardHandler handles dashboard routes
type DashboardHandler struct {
	handlers *Handlers
}

// getPendingCount returns the count of pending bookings for the host
func (h *DashboardHandler) getPendingCount(r *http.Request, hostID string) int {
	pending, _ := h.handlers.services.Booking.GetPendingBookings(r.Context(), hostID)
	return len(pending)
}

// Home renders the dashboard home page
func (h *DashboardHandler) Home(w http.ResponseWriter, r *http.Request) {
	host := middleware.GetHost(r.Context())
	if host == nil {
		h.handlers.redirect(w, r, "/auth/login")
		return
	}

	// Get upcoming bookings (exclude archived)
	bookings, _ := h.handlers.services.Booking.GetBookings(r.Context(), host.Host.ID, nil, false)

	// Get pending bookings count
	pending, _ := h.handlers.services.Booking.GetPendingBookings(r.Context(), host.Host.ID)

	// Get templates count
	templates, _ := h.handlers.services.Template.GetTemplates(r.Context(), host.Host.ID)

	connections, err := h.handlers.services.Calendar.GetCalendars(r.Context(), host.Host.ID)
	if err != nil {
		log.Printf("Error fetching calendars: %v", err)
	}

	h.handlers.render(w, "dashboard_home.html", PageData{
		Title:        "Dashboard",
		Host:         host.Host,
		Tenant:       host.Tenant,
		ActiveNav:    "home",
		PendingCount: len(pending),
		BaseURL:      h.handlers.cfg.Server.BaseURL,
		Data: map[string]interface{}{
			"Bookings":              bookings,
			"PendingCount":          len(pending),
			"Templates":             templates,
			"CalendarAccessBlocked": calendarAccessBlockedConnection(connections),
		},
	})
}

// Calendars renders the calendar connections page
func (h *DashboardHandler) Calendars(w http.ResponseWriter, r *http.Request) {
	host := middleware.GetHost(r.Context())
	if host == nil {
		h.handlers.redirect(w, r, "/auth/login")
		return
	}

	tree, err := h.handlers.services.Calendar.GetCalendarTree(r.Context(), host.Host.ID)
	if err != nil {
		log.Printf("Error fetching calendars: %v", err)
	}
	conferencing, err := h.handlers.services.Conferencing.GetConnections(r.Context(), host.Host.ID)
	if err != nil {
		log.Printf("Error fetching conferences: %v", err)
	}

	// Assign palette colors so legacy connections without a stored color get one.
	services.AssignColors(tree)
	for _, conn := range tree {
		services.AssignProviderCalendarColors(conn.Calendars)
	}

	// Build OAuth URLs
	googleAuthURL := h.handlers.services.Calendar.GetGoogleAuthURL(host.Host.ID)
	zoomAuthURL := h.handlers.services.Conferencing.GetZoomAuthURL(host.Host.ID)

	h.handlers.render(w, "dashboard_calendars.html", PageData{
		Title:        "Calendars & Integrations",
		Host:         host.Host,
		Tenant:       host.Tenant,
		ActiveNav:    "calendars",
		PendingCount: h.getPendingCount(r, host.Host.ID),
		Flash:        calendarsPageFlash(r.URL.Query()),
		Data: map[string]interface{}{
			"Calendars":             tree,
			"Conferencing":          conferencing,
			"GoogleAuthURL":         googleAuthURL,
			"ZoomAuthURL":           zoomAuthURL,
			"Palette":               paletteData,
			"DefaultCalendarID":     derefString(host.Host.DefaultCalendarID),
			"CalendarAccessBlocked": calendarAccessBlockedConnection(tree),
		},
	})
}

// derefString returns the pointed-at string or "" for nil. Used to surface
// optional FK columns (e.g. hosts.default_calendar_id) into templates without
// nil-pointer guards on every access.
func derefString(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// ConnectGoogle initiates Google Calendar OAuth flow
func (h *DashboardHandler) ConnectGoogle(w http.ResponseWriter, r *http.Request) {
	host := middleware.GetHost(r.Context())
	if host == nil {
		h.handlers.redirect(w, r, "/auth/login")
		return
	}

	authURL := h.handlers.services.Calendar.GetGoogleAuthURL(host.Host.ID)
	log.Printf("Redirecting to Google auth URL: %s", authURL)
	http.Redirect(w, r, authURL, http.StatusSeeOther)
}

// ReconnectGoogle starts a Google OAuth round trip that repairs an existing
// connection of the logged-in host in place instead of adding a new one.
// Only a connection MeetWhen cannot read calendars from can be repaired; see
// CalendarService.ReconnectGoogleCalendar.
func (h *DashboardHandler) ReconnectGoogle(w http.ResponseWriter, r *http.Request) {
	host := middleware.GetHost(r.Context())
	if host == nil {
		h.handlers.redirect(w, r, "/auth/login")
		return
	}

	conn, err := h.handlers.services.Calendar.GetCalendar(r.Context(), r.PathValue("id"))
	if err != nil || conn == nil || conn.HostID != host.Host.ID || !services.CalendarAccessNotGranted(conn) {
		h.handlers.redirect(w, r, "/dashboard/calendars?error="+calendarNotFoundCode)
		return
	}

	authURL := h.handlers.services.Calendar.GetGoogleAuthURL(reconnectGoogleState(host.Host.ID, conn.ID))
	http.Redirect(w, r, authURL, http.StatusSeeOther)
}

// calendarAccessBlockedConnection returns the first connection MeetWhen
// cannot read calendars from, or nil. The dashboard shows a reconnect banner
// for it.
func calendarAccessBlockedConnection(conns []*models.CalendarConnection) *models.CalendarConnection {
	for _, c := range conns {
		if services.CalendarAccessNotGranted(c) {
			return c
		}
	}
	return nil
}

// ConnectCalDAV handles CalDAV connection form
func (h *DashboardHandler) ConnectCalDAV(w http.ResponseWriter, r *http.Request) {
	host := middleware.GetHost(r.Context())
	if host == nil {
		h.handlers.redirect(w, r, "/auth/login")
		return
	}

	if err := r.ParseForm(); err != nil {
		h.handlers.redirect(w, r, "/dashboard/calendars?error=invalid_form")
		return
	}

	// Determine provider from form field (defaults to caldav)
	provider := models.CalendarProvider(r.FormValue("provider"))
	if provider == "" {
		provider = models.CalendarProviderCalDAV
	}

	input := services.CalDAVConnectInput{
		HostID:   host.Host.ID,
		Name:     r.FormValue("name"),
		URL:      r.FormValue("url"),
		Username: r.FormValue("username"),
		Password: r.FormValue("password"),
		Provider: provider,
	}

	_, err := h.handlers.services.Calendar.ConnectCalDAV(r.Context(), input)
	if err != nil {
		h.handlers.redirect(w, r, "/dashboard/calendars?error=connection_failed")
		return
	}

	h.handlers.redirect(w, r, "/dashboard/calendars?success=calendar_connected")
}

// DisconnectCalendar removes a calendar connection
func (h *DashboardHandler) DisconnectCalendar(w http.ResponseWriter, r *http.Request) {
	host := middleware.GetHost(r.Context())
	if host == nil {
		h.handlers.redirect(w, r, "/auth/login")
		return
	}

	calendarID := r.PathValue("id")
	_ = h.handlers.services.Calendar.DisconnectCalendar(r.Context(), host.Host.ID, calendarID)

	h.handlers.redirect(w, r, "/dashboard/calendars")
}

// DisconnectConferencing removes a conferencing provider connection (currently Zoom).
func (h *DashboardHandler) DisconnectConferencing(w http.ResponseWriter, r *http.Request) {
	host := middleware.GetHost(r.Context())
	if host == nil {
		h.handlers.redirect(w, r, "/auth/login")
		return
	}

	provider := models.ConferencingProvider(r.PathValue("provider"))
	switch provider {
	case models.ConferencingProviderZoom:
		// allowed
	default:
		h.handlers.redirect(w, r, "/dashboard/calendars?error=unsupported_provider")
		return
	}

	if err := h.handlers.services.Conferencing.DisconnectProvider(r.Context(), host.Host.ID, provider); err != nil {
		log.Printf("[CONFERENCING] disconnect failed for host=%s provider=%s: %v", host.Host.ID, provider, err)
		h.handlers.redirect(w, r, "/dashboard/calendars?error=disconnect_failed")
		return
	}

	hostID := host.Host.ID
	h.handlers.services.AuditLog.Log(r.Context(), host.Tenant.ID, &hostID, "conferencing.disconnected", "conferencing", "",
		models.JSONMap{"provider": string(provider)}, clientIP(r))

	h.handlers.redirect(w, r, "/dashboard/calendars?success=zoom_disconnected")
}

// RefreshCalendarSync manually triggers a sync check for a connection. It both
// re-enumerates the connection's provider calendars and tests connectivity by
// fetching busy times for each one.
func (h *DashboardHandler) RefreshCalendarSync(w http.ResponseWriter, r *http.Request) {
	host := middleware.GetHost(r.Context())
	if host == nil {
		h.handlers.redirect(w, r, "/auth/login")
		return
	}

	connectionID := r.PathValue("id")

	err := h.handlers.services.Calendar.RefreshConnection(r.Context(), host.Host.ID, connectionID)

	if r.Header.Get("HX-Request") == "true" {
		conn, calErr := h.handlers.services.Calendar.GetCalendar(r.Context(), connectionID)
		if calErr != nil || conn == nil || conn.HostID != host.Host.ID {
			http.Error(w, "Calendar not found", http.StatusNotFound)
			return
		}
		children, _ := h.handlers.services.Calendar.GetProviderCalendarsForConnection(r.Context(), host.Host.ID, connectionID)
		conn.Calendars = children

		services.AssignColors([]*models.CalendarConnection{conn})
		services.AssignProviderCalendarColors(conn.Calendars)

		data := map[string]interface{}{
			"Calendar":          conn,
			"Palette":           paletteData,
			"DefaultCalendarID": derefString(host.Host.DefaultCalendarID),
		}
		// A transient failure writes no status, so the card would look
		// unchanged; tell the host why. Scope and other failures show
		// through the card's sync error.
		if errors.Is(err, services.ErrCalendarTransient) {
			data["RefreshNotice"] = refreshUnavailableNotice
		}
		h.handlers.renderPartial(w, "calendar_card_partial.html", data)
		return
	}

	if err != nil {
		log.Printf("Calendar sync refresh failed for %s: %v", connectionID, err)
	}
	h.handlers.redirect(w, r, refreshRedirect(err))
}

const refreshUnavailableNotice = "Couldn't reach your calendar provider just now. Nothing was changed; we'll keep retrying in the background."

// refreshRedirect returns where to send the user after a non-HTMX manual
// refresh, carrying a code for the outcome.
func refreshRedirect(err error) string {
	switch {
	case err == nil:
		return "/dashboard/calendars?success=sync_complete"
	case errors.Is(err, services.ErrCalendarScope):
		return "/dashboard/calendars?error=" + calendarScopeMissingCode
	case errors.Is(err, services.ErrCalendarTransient):
		return "/dashboard/calendars?error=sync_unavailable"
	}
	return "/dashboard/calendars?error=sync_failed"
}

// ToggleSubCalendarPoll toggles whether a provider calendar contributes its
// busy times to availability. The form value `poll_busy` is "on" / "off".
// Returns the updated sub-calendar row partial for HTMX.
func (h *DashboardHandler) ToggleSubCalendarPoll(w http.ResponseWriter, r *http.Request) {
	host := middleware.GetHost(r.Context())
	if host == nil {
		h.handlers.redirect(w, r, "/auth/login")
		return
	}

	pcID := r.PathValue("id")
	pollBusy := r.FormValue("poll_busy") == "on" || r.FormValue("poll_busy") == "true"

	if err := h.handlers.services.Calendar.SetProviderCalendarPollBusy(r.Context(), host.Host.ID, pcID, pollBusy); err != nil {
		log.Printf("[CALENDAR] toggle poll_busy failed for %s: %v", pcID, err)
		http.Error(w, "Calendar not found", http.StatusNotFound)
		return
	}

	pc, _ := h.handlers.services.Calendar.GetProviderCalendar(r.Context(), host.Host.ID, pcID)
	if pc == nil {
		http.Error(w, "Calendar not found", http.StatusNotFound)
		return
	}

	if r.Header.Get("HX-Request") == "true" {
		// Reload the host to surface any default-calendar change made by a
		// concurrent request; the row template needs the current value.
		fresh, _ := h.handlers.repos.Host.GetByID(r.Context(), host.Host.ID)
		def := ""
		if fresh != nil {
			def = derefString(fresh.DefaultCalendarID)
		}
		h.handlers.renderPartial(w, "sub_calendar_row.html", map[string]interface{}{
			"Calendar":          pc,
			"Palette":           paletteData,
			"DefaultCalendarID": def,
		})
		return
	}
	h.handlers.redirect(w, r, "/dashboard/calendars")
}

// SetDefaultSubCalendar promotes a provider calendar to be the host's
// fallback default for booking events that don't pick a calendar explicitly
// (and as the fallback target for pooled-host bookings).
//
// HTMX response: returns the new-default's connection card as the primary
// swap target. If the previous default lived under a *different* connection,
// that connection's card is appended with hx-swap-oob="true" so HTMX also
// removes the now-stale "default" badge there in the same round-trip.
// Without the OOB swap two cards could visibly show the default badge until
// a full page reload.
func (h *DashboardHandler) SetDefaultSubCalendar(w http.ResponseWriter, r *http.Request) {
	host := middleware.GetHost(r.Context())
	if host == nil {
		h.handlers.redirect(w, r, "/auth/login")
		return
	}

	// Capture the previous default *before* we mutate it; the request-scoped
	// host struct holds the value loaded by auth middleware so it pre-dates
	// this handler's update.
	prevDefaultID := derefString(host.Host.DefaultCalendarID)

	pcID := r.PathValue("id")
	pc, err := h.handlers.services.Calendar.GetProviderCalendar(r.Context(), host.Host.ID, pcID)
	if err != nil || pc == nil {
		http.Error(w, "Calendar not found", http.StatusNotFound)
		return
	}
	if !pc.IsWritable {
		http.Error(w, "Calendar is read-only", http.StatusBadRequest)
		return
	}

	if err := h.handlers.services.Calendar.SetDefaultProviderCalendar(r.Context(), host.Host.ID, pcID); err != nil {
		log.Printf("[CALENDAR] set default failed for %s: %v", pcID, err)
		http.Error(w, "Failed to set default", http.StatusInternalServerError)
		return
	}

	if r.Header.Get("HX-Request") == "true" {
		// Primary swap: the connection card that now owns the default.
		newConn, calErr := h.handlers.services.Calendar.GetCalendar(r.Context(), pc.ConnectionID)
		if calErr != nil || newConn == nil {
			http.Error(w, "Calendar not found", http.StatusNotFound)
			return
		}
		newChildren, _ := h.handlers.services.Calendar.GetProviderCalendarsForConnection(r.Context(), host.Host.ID, newConn.ID)
		newConn.Calendars = newChildren
		services.AssignColors([]*models.CalendarConnection{newConn})
		services.AssignProviderCalendarColors(newConn.Calendars)

		h.handlers.renderPartial(w, "calendar_card_partial.html", map[string]interface{}{
			"Calendar":          newConn,
			"Palette":           paletteData,
			"DefaultCalendarID": pcID,
		})

		// OOB swap: if the previous default lived under a different connection,
		// append its refreshed card so HTMX also removes the stale badge there.
		if prevDefaultID != "" && prevDefaultID != pcID {
			prevPC, _ := h.handlers.services.Calendar.GetProviderCalendar(r.Context(), host.Host.ID, prevDefaultID)
			if prevPC != nil && prevPC.ConnectionID != pc.ConnectionID {
				oldConn, oldErr := h.handlers.services.Calendar.GetCalendar(r.Context(), prevPC.ConnectionID)
				if oldErr == nil && oldConn != nil {
					oldChildren, _ := h.handlers.services.Calendar.GetProviderCalendarsForConnection(r.Context(), host.Host.ID, oldConn.ID)
					oldConn.Calendars = oldChildren
					services.AssignColors([]*models.CalendarConnection{oldConn})
					services.AssignProviderCalendarColors(oldConn.Calendars)

					h.handlers.renderPartial(w, "calendar_card_partial.html", map[string]interface{}{
						"Calendar":          oldConn,
						"Palette":           paletteData,
						"DefaultCalendarID": pcID,
						"OOB":               true,
					})
				}
			}
		}
		return
	}
	h.handlers.redirect(w, r, "/dashboard/calendars")
}

// UpdateSubCalendarColor updates a provider calendar's color and returns the
// updated swatch fieldset for HTMX swap.
func (h *DashboardHandler) UpdateSubCalendarColor(w http.ResponseWriter, r *http.Request) {
	host := middleware.GetHost(r.Context())
	if host == nil {
		h.handlers.redirect(w, r, "/auth/login")
		return
	}

	pcID := r.PathValue("id")
	color := r.FormValue("color")

	valid := false
	for _, c := range services.CalendarPalette {
		if c == color {
			valid = true
			break
		}
	}
	if !valid {
		http.Error(w, "invalid color", http.StatusBadRequest)
		return
	}

	if err := h.handlers.repos.ProviderCalendar.UpdateColor(r.Context(), host.Host.ID, pcID, color); err != nil {
		log.Printf("[CALENDAR] sub-calendar color update failed for %s: %v", pcID, err)
		http.Error(w, "failed to update color", http.StatusInternalServerError)
		return
	}

	h.handlers.renderPartial(w, "color_swatch_fieldset.html", map[string]interface{}{
		"CalendarID":   pcID,
		"CurrentColor": color,
		"Palette":      paletteData,
		"FormAction":   "/dashboard/calendars/sub/" + pcID + "/color",
	})
}

// SetDefaultCalendar sets a provider calendar as the host's fallback default.
// The id may either be a provider_calendars.id (preferred) or a calendar
// connection id, in which case we fall back to that connection's primary
// calendar — this preserves backwards compatibility with older URLs.
func (h *DashboardHandler) SetDefaultCalendar(w http.ResponseWriter, r *http.Request) {
	host := middleware.GetHost(r.Context())
	if host == nil {
		h.handlers.redirect(w, r, "/auth/login")
		return
	}

	id := r.PathValue("id")

	// Try as a provider_calendars.id first.
	pc, err := h.handlers.services.Calendar.GetProviderCalendar(r.Context(), host.Host.ID, id)
	if err == nil && pc != nil {
		_ = h.handlers.services.Calendar.SetDefaultProviderCalendar(r.Context(), host.Host.ID, pc.ID)
		h.handlers.redirect(w, r, "/dashboard/calendars")
		return
	}

	// Otherwise treat as a connection id and pick its primary calendar.
	conn, err := h.handlers.services.Calendar.GetCalendar(r.Context(), id)
	if err == nil && conn != nil && conn.HostID == host.Host.ID {
		children, _ := h.handlers.services.Calendar.GetCalendarTree(r.Context(), host.Host.ID)
		for _, c := range children {
			if c.ID != conn.ID {
				continue
			}
			for _, child := range c.Calendars {
				if child.IsPrimary {
					_ = h.handlers.services.Calendar.SetDefaultProviderCalendar(r.Context(), host.Host.ID, child.ID)
					break
				}
			}
		}
	}

	h.handlers.redirect(w, r, "/dashboard/calendars")
}

// AgendaDayPartial handles GET /dashboard/agenda/day-detail and returns the
// day_detail.html partial as an HTML fragment for HTMX innerHTML swap.
func (h *DashboardHandler) AgendaDayPartial(w http.ResponseWriter, r *http.Request) {
	host := middleware.GetHost(r.Context())
	if host == nil {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}

	// Parse optional date query param; default to today.
	dateStr := r.URL.Query().Get("date")
	var date time.Time
	if dateStr != "" {
		var parseErr error
		date, parseErr = time.Parse("2006-01-02", dateStr)
		if parseErr != nil {
			http.Error(w, "invalid date", http.StatusBadRequest)
			return
		}
	} else {
		date = time.Now()
	}

	view, err := h.handlers.services.Agenda.GetDay(r.Context(), host.Host.ID, date)
	if err != nil {
		log.Printf("[AGENDA] AgendaDayPartial error: %v", err)
		http.Error(w, "failed to load agenda", http.StatusInternalServerError)
		return
	}

	h.handlers.renderPartial(w, "day_detail.html", map[string]interface{}{
		"Events": view.Events,
	})
}

// paletteData returns the ordered palette slice used by color picker templates.
var paletteData = []map[string]string{
	{"Hex": "#378ADD", "Name": "Blue"},
	{"Hex": "#1D9E75", "Name": "Teal"},
	{"Hex": "#D85A30", "Name": "Coral"},
	{"Hex": "#7F77DD", "Name": "Purple"},
	{"Hex": "#639922", "Name": "Green"},
	{"Hex": "#BA7517", "Name": "Amber"},
	{"Hex": "#D4537E", "Name": "Pink"},
	{"Hex": "#E24B4A", "Name": "Red"},
	{"Hex": "#5F5E5A", "Name": "Gray"},
}

// UpdateCalendarColor handles POST /dashboard/calendars/{id}/color.
// It validates the submitted color is a CalendarPalette value, persists it,
// and returns the updated color swatch fieldset partial for HTMX swap.
func (h *DashboardHandler) UpdateCalendarColor(w http.ResponseWriter, r *http.Request) {
	host := middleware.GetHost(r.Context())
	if host == nil {
		h.handlers.redirect(w, r, "/auth/login")
		return
	}

	calendarID := r.PathValue("id")
	color := r.FormValue("color")

	// Validate that color is one of the 9 palette values.
	valid := false
	for _, c := range services.CalendarPalette {
		if c == color {
			valid = true
			break
		}
	}
	if !valid {
		http.Error(w, "invalid color", http.StatusBadRequest)
		return
	}

	if err := h.handlers.repos.Calendar.UpdateColor(r.Context(), host.Host.ID, calendarID, color); err != nil {
		log.Printf("[CALENDAR] UpdateCalendarColor failed for %s: %v", calendarID, err)
		http.Error(w, "failed to update color", http.StatusInternalServerError)
		return
	}

	h.handlers.renderPartial(w, "color_swatch_fieldset.html", map[string]interface{}{
		"CalendarID":   calendarID,
		"CurrentColor": color,
		"Palette":      paletteData,
	})
}

// Templates renders the meeting templates list
func (h *DashboardHandler) Templates(w http.ResponseWriter, r *http.Request) {
	host := middleware.GetHost(r.Context())
	if host == nil {
		h.handlers.redirect(w, r, "/auth/login")
		return
	}

	templates, _ := h.handlers.services.Template.GetTemplates(r.Context(), host.Host.ID)
	bookingCounts, _ := h.handlers.services.Booking.GetBookingCountsByHostID(r.Context(), host.Host.ID)

	h.handlers.render(w, "dashboard_templates.html", PageData{
		Title:        "Meeting Templates",
		Host:         host.Host,
		Tenant:       host.Tenant,
		ActiveNav:    "templates",
		PendingCount: h.getPendingCount(r, host.Host.ID),
		BaseURL:      h.handlers.cfg.Server.BaseURL,
		Data: map[string]interface{}{
			"Templates":     templates,
			"BookingCounts": bookingCounts,
		},
	})
}

// NewTemplatePage renders the new template form
func (h *DashboardHandler) NewTemplatePage(w http.ResponseWriter, r *http.Request) {
	host := middleware.GetHost(r.Context())
	if host == nil {
		h.handlers.redirect(w, r, "/auth/login")
		return
	}

	calendarOptions, _ := h.handlers.services.Calendar.GetCalendarTree(r.Context(), host.Host.ID)

	h.handlers.render(w, "dashboard_template_form.html", PageData{
		Title:        "New Meeting Template",
		Host:         host.Host,
		Tenant:       host.Tenant,
		ActiveNav:    "templates",
		PendingCount: h.getPendingCount(r, host.Host.ID),
		Data: map[string]interface{}{
			"Template":        nil,
			"CalendarOptions": calendarOptions,
			"IsNew":           true,
		},
	})
}

// CreateTemplate handles template creation
func (h *DashboardHandler) CreateTemplate(w http.ResponseWriter, r *http.Request) {
	host := middleware.GetHost(r.Context())
	if host == nil {
		h.handlers.redirect(w, r, "/auth/login")
		return
	}

	if err := r.ParseForm(); err != nil {
		h.handlers.redirect(w, r, "/dashboard/templates/new?error=invalid_form")
		return
	}

	// Parse durations
	var durations []int
	for _, d := range r.Form["durations"] {
		if dur, err := strconv.Atoi(d); err == nil {
			durations = append(durations, dur)
		}
	}
	if len(durations) == 0 {
		durations = []int{30}
	}

	// Parse invitee questions
	var inviteeQuestions models.JSONArray
	if questionsJSON := r.FormValue("invitee_questions"); questionsJSON != "" {
		if err := json.Unmarshal([]byte(questionsJSON), &inviteeQuestions); err != nil {
			log.Printf("[TEMPLATE] Failed to parse invitee_questions: %v", err)
		}
	}

	// Parse availability rules
	var availabilityRules models.JSONMap
	if rulesJSON := r.FormValue("availability_rules"); rulesJSON != "" {
		if err := json.Unmarshal([]byte(rulesJSON), &availabilityRules); err != nil {
			log.Printf("[TEMPLATE] Failed to parse availability_rules: %v", err)
		}
	}

	input := services.CreateTemplateInput{
		HostID:            host.Host.ID,
		TenantID:          host.Tenant.ID,
		Slug:              r.FormValue("slug"),
		Name:              r.FormValue("name"),
		Description:       r.FormValue("description"),
		Durations:         durations,
		LocationType:      models.ConferencingProvider(r.FormValue("location_type")),
		CustomLocation:    r.FormValue("custom_location"),
		CalendarID:        r.FormValue("calendar_id"),
		RequiresApproval:  r.FormValue("requires_approval") == "on",
		MinNoticeMinutes:  parseIntOrDefault(r.FormValue("min_notice_minutes"), 60),
		MaxScheduleDays:   parseIntOrDefault(r.FormValue("max_schedule_days"), 14),
		PreBufferMinutes:  parseIntOrDefault(r.FormValue("pre_buffer_minutes"), 0),
		PostBufferMinutes: parseIntOrDefault(r.FormValue("post_buffer_minutes"), 0),
		AvailabilityRules: availabilityRules,
		InviteeQuestions:  inviteeQuestions,
		ConfirmationEmail: r.FormValue("confirmation_email"),
		ReminderEmail:     r.FormValue("reminder_email"),
		IsPrivate:         r.FormValue("is_private") == "on",
	}

	_, err := h.handlers.services.Template.CreateTemplate(r.Context(), input)
	if err != nil {
		calendarOptions, _ := h.handlers.services.Calendar.GetCalendarTree(r.Context(), host.Host.ID)
		h.handlers.render(w, "dashboard_template_form.html", PageData{
			Title:        "New Meeting Template",
			Host:         host.Host,
			Tenant:       host.Tenant,
			ActiveNav:    "templates",
			PendingCount: h.getPendingCount(r, host.Host.ID),
			Flash:        &FlashMessage{Type: "error", Message: "Failed to create template: " + err.Error()},
			Data: map[string]interface{}{
				"Template":        nil,
				"CalendarOptions": calendarOptions,
				"IsNew":           true,
			},
		})
		return
	}

	h.handlers.redirect(w, r, "/dashboard/templates")
}

// EditTemplatePage renders the edit template form
func (h *DashboardHandler) EditTemplatePage(w http.ResponseWriter, r *http.Request) {
	host := middleware.GetHost(r.Context())
	if host == nil {
		h.handlers.redirect(w, r, "/auth/login")
		return
	}

	templateID := r.PathValue("id")
	template, err := h.handlers.services.Template.GetTemplate(r.Context(), host.Host.ID, templateID)
	if err != nil || template == nil {
		h.handlers.error(w, r, http.StatusNotFound, "Template not found")
		return
	}

	calendarOptions, _ := h.handlers.services.Calendar.GetCalendarTree(r.Context(), host.Host.ID)

	// Load pooled hosts for this template
	pooledHosts, _ := h.handlers.services.Template.GetPooledHosts(r.Context(), templateID)

	// Load all hosts in the tenant for the dropdown, excluding already-pooled hosts
	allTenantHosts, _ := h.handlers.repos.Host.GetByTenantID(r.Context(), host.Tenant.ID)
	tenantHosts := filterAvailableHosts(allTenantHosts, pooledHosts)

	h.handlers.render(w, "dashboard_template_form.html", PageData{
		Title:        "Edit Template",
		Host:         host.Host,
		Tenant:       host.Tenant,
		ActiveNav:    "templates",
		PendingCount: h.getPendingCount(r, host.Host.ID),
		Data: map[string]interface{}{
			"Template":        template,
			"CalendarOptions": calendarOptions,
			"IsNew":           false,
			"PooledHosts":     pooledHosts,
			"TenantHosts":     tenantHosts,
		},
	})
}

// UpdateTemplate handles template updates
func (h *DashboardHandler) UpdateTemplate(w http.ResponseWriter, r *http.Request) {
	host := middleware.GetHost(r.Context())
	if host == nil {
		h.handlers.redirect(w, r, "/auth/login")
		return
	}

	templateID := r.PathValue("id")

	if err := r.ParseForm(); err != nil {
		h.handlers.redirect(w, r, "/dashboard/templates/"+templateID+"?error=invalid_form")
		return
	}

	// Parse durations
	var durations []int
	for _, d := range r.Form["durations"] {
		if dur, err := strconv.Atoi(d); err == nil {
			durations = append(durations, dur)
		}
	}
	if len(durations) == 0 {
		durations = []int{30}
	}

	// Parse invitee questions
	var inviteeQuestions models.JSONArray
	if questionsJSON := r.FormValue("invitee_questions"); questionsJSON != "" {
		if err := json.Unmarshal([]byte(questionsJSON), &inviteeQuestions); err != nil {
			log.Printf("[TEMPLATE] Failed to parse invitee_questions: %v", err)
		}
	}

	// Parse availability rules
	var availabilityRules models.JSONMap
	if rulesJSON := r.FormValue("availability_rules"); rulesJSON != "" {
		if err := json.Unmarshal([]byte(rulesJSON), &availabilityRules); err != nil {
			log.Printf("[TEMPLATE] Failed to parse availability_rules: %v", err)
		}
	}

	input := services.UpdateTemplateInput{
		ID:                templateID,
		HostID:            host.Host.ID,
		TenantID:          host.Tenant.ID,
		Slug:              r.FormValue("slug"),
		Name:              r.FormValue("name"),
		Description:       r.FormValue("description"),
		Durations:         durations,
		LocationType:      models.ConferencingProvider(r.FormValue("location_type")),
		CustomLocation:    r.FormValue("custom_location"),
		CalendarID:        r.FormValue("calendar_id"),
		RequiresApproval:  r.FormValue("requires_approval") == "on",
		MinNoticeMinutes:  parseIntOrDefault(r.FormValue("min_notice_minutes"), 60),
		MaxScheduleDays:   parseIntOrDefault(r.FormValue("max_schedule_days"), 14),
		PreBufferMinutes:  parseIntOrDefault(r.FormValue("pre_buffer_minutes"), 0),
		PostBufferMinutes: parseIntOrDefault(r.FormValue("post_buffer_minutes"), 0),
		AvailabilityRules: availabilityRules,
		InviteeQuestions:  inviteeQuestions,
		ConfirmationEmail: r.FormValue("confirmation_email"),
		ReminderEmail:     r.FormValue("reminder_email"),
		IsActive:          r.FormValue("is_active") == "on",
		IsPrivate:         r.FormValue("is_private") == "on",
	}

	_, err := h.handlers.services.Template.UpdateTemplate(r.Context(), input)
	if err != nil {
		h.handlers.redirect(w, r, "/dashboard/templates/"+templateID+"?error=update_failed")
		return
	}

	h.handlers.redirect(w, r, "/dashboard/templates")
}

// DeleteTemplate handles template deletion
func (h *DashboardHandler) DeleteTemplate(w http.ResponseWriter, r *http.Request) {
	host := middleware.GetHost(r.Context())
	if host == nil {
		h.handlers.redirect(w, r, "/auth/login")
		return
	}

	templateID := r.PathValue("id")
	_ = h.handlers.services.Template.DeleteTemplate(r.Context(), host.Host.ID, host.Tenant.ID, templateID)

	h.handlers.redirect(w, r, "/dashboard/templates")
}

// DuplicateTemplate handles template duplication
func (h *DashboardHandler) DuplicateTemplate(w http.ResponseWriter, r *http.Request) {
	host := middleware.GetHost(r.Context())
	if host == nil {
		h.handlers.redirect(w, r, "/auth/login")
		return
	}

	templateID := r.PathValue("id")
	duplicate, err := h.handlers.services.Template.DuplicateTemplate(r.Context(), host.Host.ID, host.Tenant.ID, templateID)
	if err != nil {
		h.handlers.redirect(w, r, "/dashboard/templates?error=duplicate_failed")
		return
	}

	// Redirect to edit page for the new template
	h.handlers.redirect(w, r, "/dashboard/templates/"+duplicate.ID)
}

// AddPooledHost adds a host to a template's pool
func (h *DashboardHandler) AddPooledHost(w http.ResponseWriter, r *http.Request) {
	host := middleware.GetHost(r.Context())
	if host == nil {
		h.handlers.redirect(w, r, "/auth/login")
		return
	}

	templateID := r.PathValue("id")

	// Verify the current host owns this template
	template, err := h.handlers.services.Template.GetTemplate(r.Context(), host.Host.ID, templateID)
	if err != nil || template == nil {
		if r.Header.Get("HX-Request") == "true" {
			http.Error(w, "Template not found", http.StatusNotFound)
			return
		}
		h.handlers.redirect(w, r, "/dashboard/templates")
		return
	}

	if err := r.ParseForm(); err != nil {
		if r.Header.Get("HX-Request") == "true" {
			http.Error(w, "Invalid form", http.StatusBadRequest)
			return
		}
		h.handlers.redirect(w, r, "/dashboard/templates/"+templateID+"?error=invalid_form")
		return
	}

	hostIDToAdd := r.FormValue("host_id")
	isOptional := r.FormValue("is_optional") == "on"

	_, err = h.handlers.services.Template.AddPooledHost(r.Context(), host.Tenant.ID, templateID, hostIDToAdd, isOptional)
	if err != nil {
		if r.Header.Get("HX-Request") == "true" {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		h.handlers.redirect(w, r, "/dashboard/templates/"+templateID+"?error=add_host_failed")
		return
	}

	// For HTMX requests, return the updated pooled hosts partial
	if r.Header.Get("HX-Request") == "true" {
		pooledHosts, _ := h.handlers.services.Template.GetPooledHosts(r.Context(), templateID)
		allTenantHosts, _ := h.handlers.repos.Host.GetByTenantID(r.Context(), host.Tenant.ID)
		tenantHosts := filterAvailableHosts(allTenantHosts, pooledHosts)
		h.handlers.renderPartial(w, "pooled_hosts_partial.html", map[string]interface{}{
			"Template":    template,
			"PooledHosts": pooledHosts,
			"TenantHosts": tenantHosts,
		})
		return
	}

	h.handlers.redirect(w, r, "/dashboard/templates/"+templateID)
}

// RemovePooledHost removes a host from a template's pool
func (h *DashboardHandler) RemovePooledHost(w http.ResponseWriter, r *http.Request) {
	host := middleware.GetHost(r.Context())
	if host == nil {
		h.handlers.redirect(w, r, "/auth/login")
		return
	}

	templateID := r.PathValue("id")
	hostIDToRemove := r.PathValue("hostId")

	// Verify the current host owns this template
	template, err := h.handlers.services.Template.GetTemplate(r.Context(), host.Host.ID, templateID)
	if err != nil || template == nil {
		if r.Header.Get("HX-Request") == "true" {
			http.Error(w, "Template not found", http.StatusNotFound)
			return
		}
		h.handlers.redirect(w, r, "/dashboard/templates")
		return
	}

	err = h.handlers.services.Template.RemovePooledHost(r.Context(), host.Tenant.ID, templateID, hostIDToRemove)
	if err != nil {
		if r.Header.Get("HX-Request") == "true" {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		h.handlers.redirect(w, r, "/dashboard/templates/"+templateID+"?error=remove_host_failed")
		return
	}

	// For HTMX requests, return the updated pooled hosts partial
	if r.Header.Get("HX-Request") == "true" {
		pooledHosts, _ := h.handlers.services.Template.GetPooledHosts(r.Context(), templateID)
		allTenantHosts, _ := h.handlers.repos.Host.GetByTenantID(r.Context(), host.Tenant.ID)
		tenantHosts := filterAvailableHosts(allTenantHosts, pooledHosts)
		h.handlers.renderPartial(w, "pooled_hosts_partial.html", map[string]interface{}{
			"Template":    template,
			"PooledHosts": pooledHosts,
			"TenantHosts": tenantHosts,
		})
		return
	}

	h.handlers.redirect(w, r, "/dashboard/templates/"+templateID)
}

// UpdatePooledHost updates a pooled host's optional status
func (h *DashboardHandler) UpdatePooledHost(w http.ResponseWriter, r *http.Request) {
	host := middleware.GetHost(r.Context())
	if host == nil {
		h.handlers.redirect(w, r, "/auth/login")
		return
	}

	templateID := r.PathValue("id")
	hostIDToUpdate := r.PathValue("hostId")

	// Verify the current host owns this template
	template, err := h.handlers.services.Template.GetTemplate(r.Context(), host.Host.ID, templateID)
	if err != nil || template == nil {
		if r.Header.Get("HX-Request") == "true" {
			http.Error(w, "Template not found", http.StatusNotFound)
			return
		}
		h.handlers.redirect(w, r, "/dashboard/templates")
		return
	}

	if err := r.ParseForm(); err != nil {
		if r.Header.Get("HX-Request") == "true" {
			http.Error(w, "Invalid form", http.StatusBadRequest)
			return
		}
		h.handlers.redirect(w, r, "/dashboard/templates/"+templateID+"?error=invalid_form")
		return
	}

	isOptional := r.FormValue("is_optional") == "on"

	err = h.handlers.services.Template.UpdatePooledHost(r.Context(), host.Tenant.ID, templateID, hostIDToUpdate, isOptional)
	if err != nil {
		if r.Header.Get("HX-Request") == "true" {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		h.handlers.redirect(w, r, "/dashboard/templates/"+templateID+"?error=update_host_failed")
		return
	}

	// For HTMX requests, return the updated pooled hosts partial
	if r.Header.Get("HX-Request") == "true" {
		pooledHosts, _ := h.handlers.services.Template.GetPooledHosts(r.Context(), templateID)
		allTenantHosts, _ := h.handlers.repos.Host.GetByTenantID(r.Context(), host.Tenant.ID)
		tenantHosts := filterAvailableHosts(allTenantHosts, pooledHosts)
		h.handlers.renderPartial(w, "pooled_hosts_partial.html", map[string]interface{}{
			"Template":    template,
			"PooledHosts": pooledHosts,
			"TenantHosts": tenantHosts,
		})
		return
	}

	h.handlers.redirect(w, r, "/dashboard/templates/"+templateID)
}

// Bookings renders the bookings list
func (h *DashboardHandler) Bookings(w http.ResponseWriter, r *http.Request) {
	host := middleware.GetHost(r.Context())
	if host == nil {
		h.handlers.redirect(w, r, "/auth/login")
		return
	}

	filter := r.URL.Query().Get("filter")
	var status *models.BookingStatus
	if filter != "" {
		s := models.BookingStatus(filter)
		status = &s
	}

	// Check if we should include archived bookings
	showArchived := r.URL.Query().Get("archived") == "true"
	bookings, _ := h.handlers.services.Booking.GetBookings(r.Context(), host.Host.ID, status, showArchived)
	templates, _ := h.handlers.services.Template.GetTemplates(r.Context(), host.Host.ID)

	// Create template map for display
	templateMap := make(map[string]*models.MeetingTemplate)
	for _, t := range templates {
		templateMap[t.ID] = t
	}

	// Calculate counts for filter bar (always exclude archived for accurate counts)
	allBookings, _ := h.handlers.services.Booking.GetBookings(r.Context(), host.Host.ID, nil, false)
	pendingStatus := models.BookingStatusPending
	pendingBookings, _ := h.handlers.services.Booking.GetBookings(r.Context(), host.Host.ID, &pendingStatus, false)
	confirmedStatus := models.BookingStatusConfirmed
	confirmedBookings, _ := h.handlers.services.Booking.GetBookings(r.Context(), host.Host.ID, &confirmedStatus, false)
	cancelledStatus := models.BookingStatusCancelled
	cancelledBookings, _ := h.handlers.services.Booking.GetBookings(r.Context(), host.Host.ID, &cancelledStatus, false)

	// Count archivable bookings (cancelled or rejected, not yet archived)
	archivableCount := 0
	// Count past unarchived bookings (any status, end_time in the past)
	now := time.Now()
	pastArchivableCount := 0
	for _, b := range allBookings {
		if (b.Status == models.BookingStatusCancelled || b.Status == models.BookingStatusRejected) && !b.IsArchived {
			archivableCount++
		}
		if !b.IsArchived && b.EndTime.Before(now) {
			pastArchivableCount++
		}
	}

	// Count bookings that need calendar retry (confirmed, no calendar event, template has calendar)
	calRetryCount := 0
	for _, b := range confirmedBookings {
		if b.CalendarEventID == "" {
			if tmpl, ok := templateMap[b.TemplateID]; ok && tmpl.CalendarID != "" {
				calRetryCount++
			}
		}
	}

	// Check for flash messages from query params
	var flash *FlashMessage
	if success := r.URL.Query().Get("success"); success == "calendar_synced" {
		flash = &FlashMessage{Type: "success", Message: "Calendar event created successfully"}
	} else if success == "calendar_bulk_synced" {
		flash = &FlashMessage{Type: "success", Message: "Calendar events synced successfully"}
	} else if errType := r.URL.Query().Get("error"); errType == "calendar_retry_failed" {
		flash = &FlashMessage{Type: "error", Message: "Failed to create calendar event. Please check your calendar connection."}
	} else if errType == "calendar_bulk_retry_failed" {
		flash = &FlashMessage{Type: "error", Message: "Some calendar events could not be synced. Please check your calendar connection."}
	}

	h.handlers.render(w, "dashboard_bookings.html", PageData{
		Title:        "Bookings",
		Host:         host.Host,
		Tenant:       host.Tenant,
		ActiveNav:    "bookings",
		PendingCount: len(pendingBookings),
		Flash:        flash,
		Data: map[string]interface{}{
			"Bookings":            bookings,
			"Templates":           templateMap,
			"Filter":              filter,
			"ShowArchived":        showArchived,
			"AllCount":            len(allBookings),
			"PendingCount":        len(pendingBookings),
			"ConfirmedCount":      len(confirmedBookings),
			"CancelledCount":      len(cancelledBookings),
			"ArchivableCount":     archivableCount,
			"PastArchivableCount": pastArchivableCount,
			"CalRetryCount":       calRetryCount,
			"HostTimezone":        host.Host.Timezone,
		},
	})
}

// ApproveBooking approves a pending booking
func (h *DashboardHandler) ApproveBooking(w http.ResponseWriter, r *http.Request) {
	host := middleware.GetHost(r.Context())
	if host == nil {
		h.handlers.redirect(w, r, "/auth/login")
		return
	}

	bookingID := r.PathValue("id")
	_, err := h.handlers.services.Booking.ApproveBooking(r.Context(), host.Host.ID, host.Tenant.ID, bookingID)
	if err != nil {
		h.handlers.redirect(w, r, "/dashboard/bookings?error=approve_failed")
		return
	}

	h.handlers.redirect(w, r, "/dashboard/bookings")
}

// RejectBooking rejects a pending booking
func (h *DashboardHandler) RejectBooking(w http.ResponseWriter, r *http.Request) {
	host := middleware.GetHost(r.Context())
	if host == nil {
		h.handlers.redirect(w, r, "/auth/login")
		return
	}

	if err := r.ParseForm(); err != nil {
		h.handlers.redirect(w, r, "/dashboard/bookings?error=invalid_form")
		return
	}

	bookingID := r.PathValue("id")
	reason := r.FormValue("reason")

	err := h.handlers.services.Booking.RejectBooking(r.Context(), host.Host.ID, host.Tenant.ID, bookingID, reason)
	if err != nil {
		h.handlers.redirect(w, r, "/dashboard/bookings?error=reject_failed")
		return
	}

	h.handlers.redirect(w, r, "/dashboard/bookings")
}

// CancelBooking cancels a booking (host action)
func (h *DashboardHandler) CancelBooking(w http.ResponseWriter, r *http.Request) {
	host := middleware.GetHost(r.Context())
	if host == nil {
		h.handlers.redirect(w, r, "/auth/login")
		return
	}

	if err := r.ParseForm(); err != nil {
		h.handlers.redirect(w, r, "/dashboard/bookings?error=invalid_form")
		return
	}

	bookingID := r.PathValue("id")
	reason := r.FormValue("reason")

	err := h.handlers.services.Booking.CancelBooking(r.Context(), bookingID, "host", reason)
	if err != nil {
		h.handlers.redirect(w, r, "/dashboard/bookings?error=cancel_failed")
		return
	}

	h.handlers.redirect(w, r, "/dashboard/bookings")
}

// ArchiveBooking archives a cancelled or rejected booking
func (h *DashboardHandler) ArchiveBooking(w http.ResponseWriter, r *http.Request) {
	host := middleware.GetHost(r.Context())
	if host == nil {
		h.handlers.redirect(w, r, "/auth/login")
		return
	}

	bookingID := r.PathValue("id")
	err := h.handlers.services.Booking.ArchiveBooking(r.Context(), host.Host.ID, host.Tenant.ID, bookingID)

	// For HTMX requests, return empty content (row disappears)
	if r.Header.Get("HX-Request") == "true" {
		if err != nil {
			http.Error(w, "Failed to archive booking", http.StatusBadRequest)
			return
		}
		// Return empty response - the row will be removed via hx-swap="outerHTML"
		w.WriteHeader(http.StatusOK)
		return
	}

	// For regular requests, redirect
	if err != nil {
		h.handlers.redirect(w, r, "/dashboard/bookings?error=archive_failed")
		return
	}

	h.handlers.redirect(w, r, "/dashboard/bookings")
}

// UnarchiveBooking restores an archived booking
func (h *DashboardHandler) UnarchiveBooking(w http.ResponseWriter, r *http.Request) {
	host := middleware.GetHost(r.Context())
	if host == nil {
		h.handlers.redirect(w, r, "/auth/login")
		return
	}

	bookingID := r.PathValue("id")
	err := h.handlers.services.Booking.UnarchiveBooking(r.Context(), host.Host.ID, host.Tenant.ID, bookingID)

	// For HTMX requests, redirect to refresh the page (we need to reload to show updated row)
	if r.Header.Get("HX-Request") == "true" {
		if err != nil {
			http.Error(w, "Failed to unarchive booking", http.StatusBadRequest)
			return
		}
		// Return HX-Redirect header to reload the page
		w.Header().Set("HX-Redirect", "/dashboard/bookings?archived=true")
		w.WriteHeader(http.StatusOK)
		return
	}

	// For regular requests, redirect
	if err != nil {
		h.handlers.redirect(w, r, "/dashboard/bookings?error=unarchive_failed&archived=true")
		return
	}

	h.handlers.redirect(w, r, "/dashboard/bookings?archived=true")
}

// BulkArchiveBookings archives all cancelled and rejected bookings
func (h *DashboardHandler) BulkArchiveBookings(w http.ResponseWriter, r *http.Request) {
	host := middleware.GetHost(r.Context())
	if host == nil {
		h.handlers.redirect(w, r, "/auth/login")
		return
	}

	count, err := h.handlers.services.Booking.BulkArchiveBookings(r.Context(), host.Host.ID, host.Tenant.ID)

	// For HTMX requests, redirect to refresh the page
	if r.Header.Get("HX-Request") == "true" {
		if err != nil {
			http.Error(w, "Failed to archive bookings", http.StatusBadRequest)
			return
		}
		// Return HX-Redirect header to reload the page
		w.Header().Set("HX-Redirect", "/dashboard/bookings")
		w.WriteHeader(http.StatusOK)
		return
	}

	// For regular requests, redirect
	if err != nil {
		h.handlers.redirect(w, r, "/dashboard/bookings?error=bulk_archive_failed")
		return
	}

	log.Printf("[DASHBOARD] Bulk archived %d bookings for host %s", count, host.Host.ID)
	h.handlers.redirect(w, r, "/dashboard/bookings")
}

// BulkArchivePastBookings archives all past bookings for a host
func (h *DashboardHandler) BulkArchivePastBookings(w http.ResponseWriter, r *http.Request) {
	host := middleware.GetHost(r.Context())
	if host == nil {
		h.handlers.redirect(w, r, "/auth/login")
		return
	}

	count, err := h.handlers.services.Booking.BulkArchivePastBookings(r.Context(), host.Host.ID, host.Tenant.ID)

	if r.Header.Get("HX-Request") == "true" {
		if err != nil {
			http.Error(w, "Failed to archive past bookings", http.StatusBadRequest)
			return
		}
		w.Header().Set("HX-Redirect", "/dashboard/bookings")
		w.WriteHeader(http.StatusOK)
		return
	}

	if err != nil {
		h.handlers.redirect(w, r, "/dashboard/bookings?error=bulk_archive_past_failed")
		return
	}

	log.Printf("[DASHBOARD] Bulk archived %d past bookings for host %s", count, host.Host.ID)
	h.handlers.redirect(w, r, "/dashboard/bookings")
}

// RetryCalendarEvent retries calendar event creation for a single booking
func (h *DashboardHandler) RetryCalendarEvent(w http.ResponseWriter, r *http.Request) {
	host := middleware.GetHost(r.Context())
	if host == nil {
		h.handlers.redirect(w, r, "/auth/login")
		return
	}

	bookingID := r.PathValue("id")
	err := h.handlers.services.Booking.RetryCalendarEvent(r.Context(), host.Host.ID, host.Tenant.ID, bookingID)
	if err != nil {
		log.Printf("[DASHBOARD] Calendar retry failed for booking %s: %v", bookingID, err)
		h.handlers.redirect(w, r, "/dashboard/bookings?error=calendar_retry_failed")
		return
	}

	h.handlers.redirect(w, r, "/dashboard/bookings?success=calendar_synced")
}

// BulkRetryCalendarEvents retries calendar event creation for all eligible bookings
func (h *DashboardHandler) BulkRetryCalendarEvents(w http.ResponseWriter, r *http.Request) {
	host := middleware.GetHost(r.Context())
	if host == nil {
		h.handlers.redirect(w, r, "/auth/login")
		return
	}

	successCount, failCount, err := h.handlers.services.Booking.BulkRetryCalendarEvents(r.Context(), host.Host.ID, host.Tenant.ID)

	if r.Header.Get("HX-Request") == "true" {
		if err != nil {
			http.Error(w, "Failed to retry calendar events", http.StatusBadRequest)
			return
		}
		w.Header().Set("HX-Redirect", "/dashboard/bookings?success=calendar_bulk_synced")
		w.WriteHeader(http.StatusOK)
		return
	}

	if err != nil || failCount > 0 {
		log.Printf("[DASHBOARD] Bulk calendar retry: %d succeeded, %d failed", successCount, failCount)
		h.handlers.redirect(w, r, "/dashboard/bookings?error=calendar_bulk_retry_failed")
		return
	}

	log.Printf("[DASHBOARD] Bulk calendar retry: %d succeeded", successCount)
	h.handlers.redirect(w, r, "/dashboard/bookings?success=calendar_bulk_synced")
}

// Settings renders the settings page
func (h *DashboardHandler) Settings(w http.ResponseWriter, r *http.Request) {
	host := middleware.GetHost(r.Context())
	if host == nil {
		h.handlers.redirect(w, r, "/auth/login")
		return
	}

	workingHours, _ := h.handlers.services.Availability.GetWorkingHours(r.Context(), host.Host.ID)

	// Group working hours by day
	hoursByDay := make(map[int][]*models.WorkingHours)
	for _, wh := range workingHours {
		hoursByDay[wh.DayOfWeek] = append(hoursByDay[wh.DayOfWeek], wh)
	}

	// Check for flash messages from query params
	var flash *FlashMessage
	if r.URL.Query().Get("success") == "updated" {
		flash = &FlashMessage{Type: "success", Message: "Settings saved successfully"}
	} else if errType := r.URL.Query().Get("error"); errType != "" {
		switch errType {
		case "slug_taken":
			flash = &FlashMessage{Type: "error", Message: "That URL slug is already taken"}
		case "update_failed":
			flash = &FlashMessage{Type: "error", Message: "Failed to save settings"}
		case "invalid_form":
			flash = &FlashMessage{Type: "error", Message: "Invalid form data"}
		default:
			flash = &FlashMessage{Type: "error", Message: "An error occurred"}
		}
	}

	h.handlers.render(w, "dashboard_settings.html", PageData{
		Title:        "Settings",
		Host:         host.Host,
		Tenant:       host.Tenant,
		ActiveNav:    "settings",
		PendingCount: h.getPendingCount(r, host.Host.ID),
		Flash:        flash,
		Data: map[string]interface{}{
			"WorkingHours": hoursByDay,
			"DayNames":     []string{"Sunday", "Monday", "Tuesday", "Wednesday", "Thursday", "Friday", "Saturday"},
		},
	})
}

// UpdateSettings updates host settings
func (h *DashboardHandler) UpdateSettings(w http.ResponseWriter, r *http.Request) {
	host := middleware.GetHost(r.Context())
	if host == nil {
		h.handlers.redirect(w, r, "/auth/login")
		return
	}

	if err := r.ParseForm(); err != nil {
		h.handlers.redirect(w, r, "/dashboard/settings?error=invalid_form")
		return
	}

	host.Host.Name = r.FormValue("name")
	host.Host.Timezone = r.FormValue("timezone")
	host.Host.SmartDurations = r.FormValue("smart_durations") == "on"

	newSlug := r.FormValue("slug")
	if newSlug != "" && newSlug != host.Host.Slug {
		// Validate slug is unique
		existing, _ := h.handlers.services.Auth.GetHostBySlug(r.Context(), host.Tenant.ID, newSlug)
		if existing != nil && existing.ID != host.Host.ID {
			h.handlers.redirect(w, r, "/dashboard/settings?error=slug_taken")
			return
		}
		host.Host.Slug = newSlug
	}

	if err := h.handlers.services.Auth.UpdateHost(r.Context(), host.Host); err != nil {
		h.handlers.redirect(w, r, "/dashboard/settings?error=update_failed")
		return
	}

	h.handlers.redirect(w, r, "/dashboard/settings?success=updated")
}

// UpdateWorkingHours updates working hours and timezone
func (h *DashboardHandler) UpdateWorkingHours(w http.ResponseWriter, r *http.Request) {
	host := middleware.GetHost(r.Context())
	if host == nil {
		h.handlers.redirect(w, r, "/auth/login")
		return
	}

	if err := r.ParseForm(); err != nil {
		h.handlers.redirect(w, r, "/dashboard/settings?error=invalid_form")
		return
	}

	// Update timezone if provided
	if timezone := r.FormValue("timezone"); timezone != "" {
		host.Host.Timezone = timezone
		if err := h.handlers.services.Auth.UpdateHost(r.Context(), host.Host); err != nil {
			h.handlers.redirect(w, r, "/dashboard/settings?error=update_failed")
			return
		}
	}

	now := models.Now()
	var hours []*models.WorkingHours

	// Parse form for each day
	for day := 0; day <= 6; day++ {
		enabled := r.FormValue("day_"+strconv.Itoa(day)+"_enabled") == "on"
		startTime := r.FormValue("day_" + strconv.Itoa(day) + "_start")
		endTime := r.FormValue("day_" + strconv.Itoa(day) + "_end")

		if startTime != "" && endTime != "" {
			hours = append(hours, &models.WorkingHours{
				ID:        uuid.New().String(),
				HostID:    host.Host.ID,
				DayOfWeek: day,
				StartTime: startTime,
				EndTime:   endTime,
				IsEnabled: enabled,
				CreatedAt: now,
				UpdatedAt: now,
			})
		}
	}

	if err := h.handlers.services.Availability.SetWorkingHours(r.Context(), host.Host.ID, hours); err != nil {
		h.handlers.redirect(w, r, "/dashboard/settings?error=update_failed")
		return
	}

	h.handlers.redirect(w, r, "/dashboard/settings?success=hours_updated")
}

func parseIntOrDefault(s string, defaultValue int) int {
	if v, err := strconv.Atoi(s); err == nil {
		return v
	}
	return defaultValue
}

// BookingDetails returns booking details as a partial (for modal display)
func (h *DashboardHandler) BookingDetails(w http.ResponseWriter, r *http.Request) {
	host := middleware.GetHost(r.Context())
	if host == nil {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}

	bookingID := r.PathValue("id")
	booking, err := h.handlers.services.Booking.GetBooking(r.Context(), bookingID)
	if err != nil || booking == nil || booking.HostID != host.Host.ID {
		http.Error(w, "Booking not found", http.StatusNotFound)
		return
	}

	// Get template for meeting name
	template, _ := h.handlers.services.Template.GetTemplate(r.Context(), host.Host.ID, booking.TemplateID)

	h.handlers.renderPartial(w, "booking_details_partial.html", map[string]interface{}{
		"Booking":      booking,
		"Template":     template,
		"HostTimezone": host.Host.Timezone,
	})
}

// EditBookingForm renders the booking-edit form as a partial. Modal-based;
// loaded via HTMX from the booking-details modal.
func (h *DashboardHandler) EditBookingForm(w http.ResponseWriter, r *http.Request) {
	host := middleware.GetHost(r.Context())
	if host == nil {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}

	bookingID := r.PathValue("id")
	booking, err := h.handlers.services.Booking.GetBooking(r.Context(), bookingID)
	if err != nil || booking == nil || booking.HostID != host.Host.ID {
		http.Error(w, "Booking not found", http.StatusNotFound)
		return
	}
	if booking.Status != models.BookingStatusConfirmed {
		http.Error(w, "Only confirmed bookings can be edited", http.StatusBadRequest)
		return
	}

	template, _ := h.handlers.services.Template.GetTemplate(r.Context(), host.Host.ID, booking.TemplateID)

	hostNotes := ""
	if booking.Answers != nil {
		if v, ok := booking.Answers["host_notes"].(string); ok {
			hostNotes = v
		}
	}

	h.handlers.renderPartial(w, "booking_edit_partial.html", map[string]interface{}{
		"Booking":                booking,
		"Template":               template,
		"HostTimezone":           host.Host.Timezone,
		"HostNotes":              hostNotes,
		"AdditionalGuestsString": strings.Join(booking.AdditionalGuests, "\n"),
		"FormError":              r.URL.Query().Get("error"),
	})
}

// UpdateBooking applies host edits, redirects back to the bookings list with
// a flash on success or the edit form with an error on failure.
func (h *DashboardHandler) UpdateBooking(w http.ResponseWriter, r *http.Request) {
	host := middleware.GetHost(r.Context())
	if host == nil {
		h.handlers.redirect(w, r, "/auth/login")
		return
	}

	bookingID := r.PathValue("id")
	if err := r.ParseForm(); err != nil {
		h.handlers.redirect(w, r, "/dashboard/bookings/"+bookingID+"/edit?error=invalid_form")
		return
	}

	notes := r.FormValue("host_notes")
	guests := splitGuestsField(r.FormValue("additional_guests"))

	input := services.UpdateBookingInput{
		HostID:           host.Host.ID,
		TenantID:         host.Tenant.ID,
		BookingID:        bookingID,
		HostNotes:        &notes,
		AdditionalGuests: &guests,
	}

	// conference_link_action: keep (default) | regenerate | custom
	switch r.FormValue("conference_link_action") {
	case "regenerate":
		input.RegenerateConferenceLink = true
	case "custom":
		v := strings.TrimSpace(r.FormValue("conference_link"))
		input.ConferenceLink = &v
	}

	_, _, err := h.handlers.services.Booking.UpdateBooking(r.Context(), input)
	if err != nil {
		log.Printf("[BOOKING] update failed for %s: %v", bookingID, err)
		flag := "update_failed"
		if errors.Is(err, services.ErrConferencingReauthRequired) {
			flag = "reauth_required"
		}
		h.handlers.redirect(w, r, "/dashboard/bookings/"+bookingID+"/edit?error="+flag)
		return
	}

	h.handlers.redirect(w, r, "/dashboard/bookings?success=updated")
}

// splitGuestsField parses the textarea contents (one guest per line, optionally
// comma-separated) into a clean slice. Final filtering/dedupe happens in the
// service via normalizeGuestList.
func splitGuestsField(raw string) []string {
	if raw == "" {
		return nil
	}
	// Replace commas with newlines so users can paste either format.
	raw = strings.ReplaceAll(raw, ",", "\n")
	lines := strings.Split(raw, "\n")
	out := make([]string, 0, len(lines))
	for _, l := range lines {
		l = strings.TrimSpace(l)
		if l != "" {
			out = append(out, l)
		}
	}
	return out
}

// AuditLogs renders the audit log viewer page (admin only)
func (h *DashboardHandler) AuditLogs(w http.ResponseWriter, r *http.Request) {
	host := middleware.GetHost(r.Context())
	if host == nil {
		h.handlers.redirect(w, r, "/auth/login")
		return
	}

	// Admin-only access
	if !host.Host.IsAdmin {
		h.handlers.error(w, r, http.StatusForbidden, "Access denied. Admin privileges required.")
		return
	}

	// Pagination parameters
	page := parseIntOrDefault(r.URL.Query().Get("page"), 1)
	if page < 1 {
		page = 1
	}
	perPage := 25
	offset := (page - 1) * perPage

	// Action filter
	actionFilter := r.URL.Query().Get("action")

	// Get audit logs
	logs, err := h.handlers.services.AuditLog.GetLogs(r.Context(), host.Tenant.ID, perPage, offset)
	if err != nil {
		log.Printf("Error fetching audit logs: %v", err)
		logs = []*models.AuditLog{}
	}

	// Get total count for pagination
	totalCount, err := h.handlers.services.AuditLog.GetLogsCount(r.Context(), host.Tenant.ID)
	if err != nil {
		log.Printf("Error counting audit logs: %v", err)
		totalCount = 0
	}

	totalPages := (totalCount + perPage - 1) / perPage
	if totalPages < 1 {
		totalPages = 1
	}

	h.handlers.render(w, "dashboard_audit_logs.html", PageData{
		Title:        "Audit Logs",
		Host:         host.Host,
		Tenant:       host.Tenant,
		ActiveNav:    "audit-logs",
		PendingCount: h.getPendingCount(r, host.Host.ID),
		Data: map[string]interface{}{
			"Logs":         logs,
			"Page":         page,
			"TotalPages":   totalPages,
			"TotalCount":   totalCount,
			"ActionFilter": actionFilter,
		},
	})
}

// Agenda renders the agenda view with today's or this week's events
func (h *DashboardHandler) Agenda(w http.ResponseWriter, r *http.Request) {
	host := middleware.GetHost(r.Context())
	if host == nil {
		h.handlers.redirect(w, r, "/auth/login")
		return
	}

	// Load host timezone
	loc, err := time.LoadLocation(host.Host.Timezone)
	if err != nil {
		log.Printf("Invalid timezone %s, falling back to UTC: %v", host.Host.Timezone, err)
		loc = time.UTC
	}

	// Get current time in host's timezone
	now := time.Now().In(loc)

	// Check view parameter
	view := r.URL.Query().Get("view")
	if view != "week" {
		view = "today"
	}

	// today-view fields populated by AgendaService.GetDay
	var agendaEvents []services.AgendaEvent
	var agendaCalendars []*models.CalendarConnection
	var lanes []services.CalendarLane
	var windowStart, windowEnd time.Time
	var hourLabels []services.HourLabel

	// week-view fields
	var weekDays []services.WeekDayView
	var weekMonday time.Time

	if view == "week" {
		// Parse optional ?week=YYYY-MM-DD; if absent or malformed fall back to now.
		weekParam := r.URL.Query().Get("week")
		weekStart := now
		if weekParam != "" {
			if parsed, parseErr := time.Parse("2006-01-02", weekParam); parseErr == nil {
				// Date-only parse yields UTC midnight; re-interpret as local midnight
				// so GetWeek's .In(loc) reads the correct calendar date.
				utcY, utcMo, utcD := parsed.UTC().Date()
				weekStart = time.Date(utcY, utcMo, utcD, 0, 0, 0, 0, loc)
			}
		}

		weekView, weekErr := h.handlers.services.Agenda.GetWeek(r.Context(), host.Host.ID, weekStart)
		if weekErr != nil {
			log.Printf("Error fetching week agenda: %v", weekErr)
		} else {
			windowStart, windowEnd = services.ComputeSharedWindow(weekView.Days)
			hourLabels = services.GenerateHourLabels(windowStart, windowEnd)
			weekDays = services.BuildWeekDayViews(weekView, windowStart, windowEnd, now)
			agendaCalendars = weekView.Calendars
			weekMonday = weekView.WeekStart
		}
	} else {
		// Today: use AgendaService for palette-aware view composition.
		agendaView, agendaErr := h.handlers.services.Agenda.GetDay(r.Context(), host.Host.ID, now)
		if agendaErr != nil {
			log.Printf("Error fetching today agenda: %v", agendaErr)
		} else {
			agendaEvents = agendaView.Events
			agendaCalendars = agendaView.Calendars
			lanes = services.LanesByCalendar(agendaView)
			windowStart, windowEnd = services.ComputeVisibleWindow(agendaView.Events, agendaView.DayStart, agendaView.DayEnd)
			hourLabels = services.GenerateHourLabels(windowStart, windowEnd)
		}
	}

	h.handlers.render(w, "dashboard_agenda.html", PageData{
		Title:        "Agenda",
		Host:         host.Host,
		Tenant:       host.Tenant,
		ActiveNav:    "agenda",
		PendingCount: h.getPendingCount(r, host.Host.ID),
		Data: map[string]interface{}{
			"Events":      agendaEvents,
			"WeekDays":    weekDays,
			"WeekMonday":  weekMonday,
			"View":        view,
			"Today":       now,
			"Timezone":    host.Host.Timezone,
			"Calendars":   agendaCalendars,
			"Lanes":       lanes,
			"WindowStart": windowStart,
			"WindowEnd":   windowEnd,
			"HourLabels":  hourLabels,
		},
	})
}

// filterAvailableHosts returns hosts that are not already in the pooled hosts list
func filterAvailableHosts(allHosts []*models.Host, pooledHosts []*models.TemplateHost) []*models.Host {
	if len(pooledHosts) == 0 {
		return allHosts
	}

	pooledMap := make(map[string]bool, len(pooledHosts))
	for _, ph := range pooledHosts {
		pooledMap[ph.HostID] = true
	}

	var available []*models.Host
	for _, h := range allHosts {
		if !pooledMap[h.ID] {
			available = append(available, h)
		}
	}
	return available
}

// Contacts renders the contacts list page
func (h *DashboardHandler) Contacts(w http.ResponseWriter, r *http.Request) {
	host := middleware.GetHost(r.Context())
	if host == nil {
		h.handlers.redirect(w, r, "/auth/login")
		return
	}

	search := r.URL.Query().Get("search")

	// Ensure contacts are backfilled from existing bookings on first access
	if err := h.handlers.services.Contact.EnsureBackfilled(r.Context(), host.Tenant.ID); err != nil {
		log.Printf("[CONTACTS] Error ensuring backfill: %v", err)
	}

	contacts, err := h.handlers.services.Contact.ListContacts(r.Context(), host.Tenant.ID, search, 0, 100)
	if err != nil {
		log.Printf("[CONTACTS] Error listing contacts: %v", err)
	}

	data := map[string]interface{}{
		"Contacts": contacts,
		"Search":   search,
	}

	// For HTMX search requests, render just the table partial
	if r.Header.Get("HX-Request") == "true" {
		h.handlers.renderPartial(w, "contacts_table_partial.html", data)
		return
	}

	h.handlers.render(w, "dashboard_contacts.html", PageData{
		Title:        "Contacts",
		Host:         host.Host,
		Tenant:       host.Tenant,
		ActiveNav:    "contacts",
		PendingCount: h.getPendingCount(r, host.Host.ID),
		BaseURL:      h.handlers.cfg.Server.BaseURL,
		Data:         data,
	})
}

// ContactBookings renders the booking history for a contact (HTMX partial)
func (h *DashboardHandler) ContactBookings(w http.ResponseWriter, r *http.Request) {
	host := middleware.GetHost(r.Context())
	if host == nil {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}

	email, err := url.PathUnescape(r.PathValue("email"))
	if err != nil || email == "" {
		http.Error(w, "Invalid email", http.StatusBadRequest)
		return
	}

	bookings, err := h.handlers.services.Contact.GetBookings(r.Context(), host.Tenant.ID, email)
	if err != nil {
		log.Printf("[CONTACTS] Error getting bookings for %s: %v", email, err)
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}

	contact, _ := h.handlers.services.Contact.GetByEmail(r.Context(), host.Tenant.ID, email)

	data := map[string]interface{}{
		"Bookings": bookings,
		"Contact":  contact,
		"Email":    email,
	}

	h.handlers.renderPartial(w, "contact_bookings_partial.html", data)
}
