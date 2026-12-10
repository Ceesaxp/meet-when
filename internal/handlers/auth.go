package handlers

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/meet-when/meet-when/internal/middleware"
	"github.com/meet-when/meet-when/internal/models"
	"github.com/meet-when/meet-when/internal/services"
)

// AuthHandler handles authentication routes
type AuthHandler struct {
	handlers *Handlers
}

// LoginPage renders the login page
func (h *AuthHandler) LoginPage(w http.ResponseWriter, r *http.Request) {
	h.handlers.render(w, "login.html", PageData{
		Title: "Login",
	})
}

// Login handles login form submission using simplified login (email + password only)
func (h *AuthHandler) Login(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		h.handlers.error(w, r, http.StatusBadRequest, "Invalid form data")
		return
	}

	input := services.SimplifiedLoginInput{
		Email:    r.FormValue("email"),
		Password: r.FormValue("password"),
	}

	result, err := h.handlers.services.Auth.SimplifiedLogin(r.Context(), input)
	if err != nil {
		h.handlers.render(w, "login.html", PageData{
			Title: "Login",
			Flash: &FlashMessage{Type: "error", Message: "Invalid email or password"},
			Data:  map[string]string{"email": input.Email},
		})
		return
	}

	// Handle multi-org case: render org selection page
	if result.RequiresOrgSelection {
		h.handlers.render(w, "login_select_org.html", PageData{
			Title: "Select Organization",
			Data: map[string]interface{}{
				"AvailableOrgs": result.AvailableOrgs,
			},
		})
		return
	}

	// Single-org case: create session and redirect to dashboard
	http.SetCookie(w, &http.Cookie{
		Name:     "session",
		Value:    result.SessionToken,
		Path:     "/",
		MaxAge:   int(h.handlers.cfg.App.SessionDuration / time.Second),
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
	})

	h.handlers.redirect(w, r, "/dashboard")
}

// RegisterPage renders the registration page
func (h *AuthHandler) RegisterPage(w http.ResponseWriter, r *http.Request) {
	// Preserve ref parameter from query string (e.g., from signup tracking)
	ref := r.URL.Query().Get("ref")

	h.handlers.render(w, "register.html", PageData{
		Title: "Create Account",
		Data: map[string]interface{}{
			"ref": ref,
		},
	})
}

// Register handles registration form submission
func (h *AuthHandler) Register(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		h.handlers.error(w, r, http.StatusBadRequest, "Invalid form data")
		return
	}

	input := services.RegisterInput{
		TenantName: r.FormValue("tenant_name"),
		TenantSlug: r.FormValue("tenant_slug"),
		Name:       r.FormValue("name"),
		Email:      r.FormValue("email"),
		Password:   r.FormValue("password"),
		Timezone:   r.FormValue("timezone"),
	}

	result, err := h.handlers.services.Auth.Register(r.Context(), input)
	if err != nil {
		message := "Registration failed"
		switch err {
		case services.ErrEmailExists:
			message = "Email already registered"
		case services.ErrTenantExists:
			message = "Organization name already taken"
		case services.ErrInvalidEmail:
			message = "Invalid email format"
		case services.ErrWeakPassword:
			message = "Password must be at least 8 characters"
		}

		// Preserve ref parameter on error
		ref := r.FormValue("ref")

		h.handlers.render(w, "register.html", PageData{
			Title: "Create Account",
			Flash: &FlashMessage{Type: "error", Message: message},
			Data: map[string]interface{}{
				"tenant_name": input.TenantName,
				"tenant_slug": input.TenantSlug,
				"name":        input.Name,
				"email":       input.Email,
				"timezone":    input.Timezone,
				"ref":         ref,
			},
		})
		return
	}

	// Set session cookie
	http.SetCookie(w, &http.Cookie{
		Name:     "session",
		Value:    result.SessionToken,
		Path:     "/",
		MaxAge:   int(h.handlers.cfg.App.SessionDuration / time.Second),
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
	})

	// Track signup conversion if ref parameter indicates booking source
	ref := r.FormValue("ref")
	if ref != "" && len(ref) > 8 && ref[:8] == "booking:" {
		// Mark the most recent unregistered conversion for this email as registered
		// Ignore errors - don't block registration flow
		_ = h.handlers.repos.SignupConversion.MarkRegistered(r.Context(), input.Email)
	}

	// Redirect new users to onboarding
	h.handlers.redirect(w, r, "/onboarding/step/1")
}

// Logout handles logout
func (h *AuthHandler) Logout(w http.ResponseWriter, r *http.Request) {
	cookie, err := r.Cookie("session")
	if err == nil {
		_ = h.handlers.services.Session.DeleteSession(r.Context(), cookie.Value)
	}

	http.SetCookie(w, &http.Cookie{
		Name:     "session",
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
	})

	h.handlers.redirect(w, r, "/auth/login")
}

// GoogleCallback handles Google OAuth callback
func (h *AuthHandler) GoogleCallback(w http.ResponseWriter, r *http.Request) {
	code := r.URL.Query().Get("code")
	state := r.URL.Query().Get("state")

	if code == "" {
		h.handlers.error(w, r, http.StatusBadRequest, "Missing authorization code")
		return
	}

	// State contains hostID for calendar connection
	// For login/register, it would be different
	if state != "" {
		st := parseGoogleCalendarState(state)
		if !h.calendarStateMatchesSession(w, r, st) {
			return
		}
		if st.ReconnectConnectionID != "" {
			h.reconnectGoogleCalendar(w, r, st, code)
			return
		}
		fromOnboarding := st.FromOnboarding

		// This is a calendar connection callback
		// The state should contain the host ID
		_, err := h.handlers.services.Calendar.ConnectGoogleCalendar(r.Context(), services.GoogleCalendarConnectInput{
			HostID:      st.HostID,
			AuthCode:    code,
			RedirectURI: h.handlers.cfg.OAuth.Google.RedirectURL,
		})
		if err != nil {
			h.handlers.redirect(w, r, googleConnectErrorRedirect(err, fromOnboarding))
			return
		}
		if fromOnboarding {
			h.handlers.redirect(w, r, "/onboarding/step/3")
		} else {
			h.handlers.redirect(w, r, "/dashboard/calendars?success=calendar_connected")
		}
		return
	}

	h.handlers.error(w, r, http.StatusBadRequest, "Invalid state")
}

// calendarStateMatchesSession reports whether the host logged in on r's
// session is the host named in the calendar OAuth state, so a forged state
// cannot attach a Google grant to someone else's account. When it is not, it
// redirects (to login without a session) and returns false.
func (h *AuthHandler) calendarStateMatchesSession(w http.ResponseWriter, r *http.Request, st googleCalendarState) bool {
	host := middleware.SessionHost(r, h.handlers.services.Session)
	if host == nil {
		log.Printf("[CALENDAR] Google callback without a valid session for state host %s", st.HostID)
		h.handlers.redirect(w, r, "/auth/login")
		return false
	}
	if host.Host.ID != st.HostID {
		log.Printf("[CALENDAR] WARNING: Google callback state host %s does not match session host %s; ignoring", st.HostID, host.Host.ID)
		h.handlers.redirect(w, r, "/dashboard/calendars?error=connection_failed")
		return false
	}
	return true
}

// googleCalendarState is the decoded OAuth state of a Google Calendar
// connect: "hostID" (dashboard connect), "hostID:onboarding" (onboarding
// connect) or "hostID:reconnect:connectionID" (repair an existing connection).
type googleCalendarState struct {
	HostID                string
	FromOnboarding        bool
	ReconnectConnectionID string
}

const (
	onboardingStateSuffix = ":onboarding"
	reconnectStateMarker  = ":reconnect:"
)

// reconnectGoogleState is the OAuth state that repairs connectionID in place.
func reconnectGoogleState(hostID, connectionID string) string {
	return hostID + reconnectStateMarker + connectionID
}

// parseGoogleCalendarState decodes a Google Calendar OAuth state. Anything
// that is not a well-formed onboarding or reconnect state is a plain host ID.
func parseGoogleCalendarState(state string) googleCalendarState {
	if hostID, connID, ok := strings.Cut(state, reconnectStateMarker); ok &&
		hostID != "" && connID != "" && !strings.Contains(connID, ":") {
		return googleCalendarState{HostID: hostID, ReconnectConnectionID: connID}
	}
	if hostID, ok := strings.CutSuffix(state, onboardingStateSuffix); ok && hostID != "" {
		return googleCalendarState{HostID: hostID, FromOnboarding: true}
	}
	return googleCalendarState{HostID: state}
}

// reconnectGoogleCalendar finishes a reconnect OAuth round trip by repairing
// the existing connection, then returns the host to the calendars page.
func (h *AuthHandler) reconnectGoogleCalendar(w http.ResponseWriter, r *http.Request, st googleCalendarState, code string) {
	err := h.handlers.services.Calendar.ReconnectGoogleCalendar(r.Context(), st.HostID, st.ReconnectConnectionID, code, h.handlers.cfg.OAuth.Google.RedirectURL)
	if err != nil {
		log.Printf("[CALENDAR] reconnect of connection %s failed: %v", st.ReconnectConnectionID, err)
		h.handlers.redirect(w, r, googleReconnectErrorRedirect(err))
		return
	}
	h.handlers.redirect(w, r, "/dashboard/calendars?success="+calendarReconnectedCode)
}

// googleReconnectErrorRedirect is googleConnectErrorRedirect for a reconnect,
// with its own code for a connection the host does not own.
func googleReconnectErrorRedirect(err error) string {
	if errors.Is(err, services.ErrCalendarNotFound) {
		return "/dashboard/calendars?error=" + calendarNotFoundCode
	}
	return googleConnectErrorRedirect(err, false)
}

const (
	// calendarNotFoundCode is the ?error= code for a reconnect of a
	// connection that does not exist or belongs to someone else.
	calendarNotFoundCode = "calendar_not_found"
	// calendarReconnectedCode is the ?success= code after a reconnect.
	calendarReconnectedCode = "calendar_reconnected"
)

// googleConnectErrorRedirect returns where to send the user after a failed
// Google Calendar connect, carrying an error code the page renders.
func googleConnectErrorRedirect(err error, fromOnboarding bool) string {
	code := "connection_failed"
	if errors.Is(err, services.ErrCalendarScope) {
		code = calendarScopeMissingCode
	}
	if fromOnboarding {
		return "/onboarding/step/2?error=" + code
	}
	return "/dashboard/calendars?error=" + code
}

// calendarScopeMissingCode is the ?error= code for a Google connect where the
// user did not grant calendar read access.
const calendarScopeMissingCode = "calendar_scope_missing"

// calendarsPageFlash returns the calendars page flash for its ?error= or
// ?success= code, or nil.
func calendarsPageFlash(query url.Values) *FlashMessage {
	if query.Get("success") == calendarReconnectedCode {
		return &FlashMessage{
			Type:    "success",
			Message: "Google Calendar reconnected. MeetWhen can see when you're busy again.",
		}
	}
	return calendarConnectErrorFlash(query.Get("error"))
}

// calendarConnectErrorFlash returns the flash message for a calendar-connect
// ?error= code, or nil when the code has no dedicated message.
func calendarConnectErrorFlash(code string) *FlashMessage {
	if code != calendarScopeMissingCode {
		return nil
	}
	return &FlashMessage{
		Type:    "error",
		Message: "Google didn't give MeetWhen permission to see your calendars. Please connect again and leave the 'See your calendars' / calendar access box ticked.",
	}
}

// ZoomCallback handles Zoom OAuth callback
func (h *AuthHandler) ZoomCallback(w http.ResponseWriter, r *http.Request) {
	code := r.URL.Query().Get("code")
	state := r.URL.Query().Get("state")

	if code == "" {
		h.handlers.error(w, r, http.StatusBadRequest, "Missing authorization code")
		return
	}

	if state != "" {
		_, err := h.handlers.services.Conferencing.ConnectZoom(r.Context(), state, code, h.handlers.cfg.OAuth.Zoom.RedirectURL)
		if err != nil {
			h.handlers.redirect(w, r, "/dashboard/calendars?error=zoom_connection_failed")
			return
		}
		h.handlers.redirect(w, r, "/dashboard/calendars?success=zoom_connected")
		return
	}

	h.handlers.error(w, r, http.StatusBadRequest, "Invalid state")
}

// SelectOrg handles organization selection for multi-org users
func (h *AuthHandler) SelectOrg(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		h.handlers.error(w, r, http.StatusBadRequest, "Invalid form data")
		return
	}

	hostID := r.FormValue("host_id")
	selectionToken := r.FormValue("selection_token")

	if hostID == "" || selectionToken == "" {
		h.handlers.redirect(w, r, "/auth/login?error=invalid_selection")
		return
	}

	input := services.CompleteOrgSelectionInput{
		HostID:         hostID,
		SelectionToken: selectionToken,
	}

	_, sessionToken, err := h.handlers.services.Auth.CompleteOrgSelection(r.Context(), input)
	if err != nil {
		// Redirect to login with error message for invalid/expired token
		h.handlers.redirect(w, r, "/auth/login?error=session_expired")
		return
	}

	// Set session cookie and redirect to dashboard
	http.SetCookie(w, &http.Cookie{
		Name:     "session",
		Value:    sessionToken,
		Path:     "/",
		MaxAge:   int(h.handlers.cfg.App.SessionDuration / time.Second),
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
	})

	h.handlers.redirect(w, r, "/dashboard")
}

// TrackSignupCTA tracks when an invitee clicks the signup CTA from booking confirmation
func (h *AuthHandler) TrackSignupCTA(w http.ResponseWriter, r *http.Request) {
	// Get ref parameter
	ref := r.URL.Query().Get("ref")

	// Parse ref format: "booking:{token}"
	if ref != "" && len(ref) > 8 && ref[:8] == "booking:" {
		token := ref[8:]

		// Look up booking by token
		booking, err := h.handlers.services.Booking.GetBookingByToken(r.Context(), token)
		if err == nil && booking != nil {
			// Get tenant ID from the booking's host
			host, err := h.handlers.repos.Host.GetByID(r.Context(), booking.Booking.HostID)
			if err == nil && host != nil {
				// Create signup conversion record
				conversion := &models.SignupConversion{
					ID:              uuid.New().String(),
					SourceBookingID: &booking.Booking.ID,
					InviteeEmail:    booking.Booking.InviteeEmail,
					ClickedAt:       models.Now(),
					RegisteredAt:    nil,
					TenantID:        host.TenantID,
					CreatedAt:       models.Now(),
					UpdatedAt:       models.Now(),
				}

				// Log the conversion (ignore errors - don't block redirect)
				_ = h.handlers.repos.SignupConversion.Create(r.Context(), conversion)
			}
		}
	}

	// Always redirect to register page with ref parameter preserved
	if ref != "" {
		h.handlers.redirect(w, r, "/auth/register?ref="+ref)
	} else {
		h.handlers.redirect(w, r, "/auth/register")
	}
}

// GoogleSignupStart initiates the Google OAuth flow for signup.
// GET /auth/google/signup
func (h *AuthHandler) GoogleSignupStart(w http.ResponseWriter, r *http.Request) {
	authURL, nonce, err := h.handlers.services.Auth.GetGoogleAuthURL("signup")
	if err != nil {
		log.Printf("Error generating Google auth URL: %v", err)
		h.handlers.render(w, "register.html", PageData{
			Title: "Create Account",
			Flash: &FlashMessage{Type: "error", Message: "Failed to connect to Google. Please try again."},
		})
		return
	}

	// Store nonce in HttpOnly cookie for CSRF verification on callback
	http.SetCookie(w, &http.Cookie{
		Name:     "google_auth_nonce",
		Value:    nonce,
		Path:     "/",
		MaxAge:   600, // 10 minutes
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
	})

	// Store ref parameter if present, so we can recover it after callback
	if ref := r.URL.Query().Get("ref"); ref != "" {
		http.SetCookie(w, &http.Cookie{
			Name:     "google_auth_ref",
			Value:    ref,
			Path:     "/",
			MaxAge:   600,
			HttpOnly: true,
			SameSite: http.SameSiteLaxMode,
		})
	}

	http.Redirect(w, r, authURL, http.StatusFound)
}

// GoogleLoginStart initiates the Google OAuth flow for login.
// GET /auth/google/login
func (h *AuthHandler) GoogleLoginStart(w http.ResponseWriter, r *http.Request) {
	authURL, nonce, err := h.handlers.services.Auth.GetGoogleAuthURL("login")
	if err != nil {
		log.Printf("Error generating Google auth URL: %v", err)
		h.handlers.render(w, "login.html", PageData{
			Title: "Login",
			Flash: &FlashMessage{Type: "error", Message: "Failed to connect to Google. Please try again."},
		})
		return
	}

	// Store nonce in HttpOnly cookie for CSRF verification on callback
	http.SetCookie(w, &http.Cookie{
		Name:     "google_auth_nonce",
		Value:    nonce,
		Path:     "/",
		MaxAge:   600, // 10 minutes
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
	})

	http.Redirect(w, r, authURL, http.StatusFound)
}

// GoogleAuthCallback handles the Google OAuth callback for auth flows (login/signup).
// GET /auth/google/auth-callback
func (h *AuthHandler) GoogleAuthCallback(w http.ResponseWriter, r *http.Request) {
	code := r.URL.Query().Get("code")
	state := r.URL.Query().Get("state")

	isNative := isNativeFlow(state)

	if code == "" {
		if isNative {
			nativeFlowErrorRedirect(w, r, "Google authentication was cancelled or failed.", h.handlers.cfg.Server.BaseURL)
			return
		}
		h.handlers.render(w, "login.html", PageData{
			Title: "Login",
			Flash: &FlashMessage{Type: "error", Message: "Google authentication was cancelled or failed."},
		})
		return
	}

	// Retrieve CSRF nonce from cookie
	nonceCookie, err := r.Cookie("google_auth_nonce")
	if err != nil || nonceCookie.Value == "" {
		if isNative {
			nativeFlowErrorRedirect(w, r, "Authentication session expired. Please try again.", h.handlers.cfg.Server.BaseURL)
			return
		}
		h.handlers.render(w, "login.html", PageData{
			Title: "Login",
			Flash: &FlashMessage{Type: "error", Message: "Authentication session expired. Please try again."},
		})
		return
	}

	// Clear the nonce cookie
	http.SetCookie(w, &http.Cookie{
		Name:     "google_auth_nonce",
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
	})

	// Validate callback and get user info
	userInfo, flow, err := h.handlers.services.Auth.HandleGoogleCallback(code, state, nonceCookie.Value)
	if err != nil {
		log.Printf("Google auth callback error: %v", err)
		if isNative {
			nativeFlowErrorRedirect(w, r, "Google authentication failed. Please try again.", h.handlers.cfg.Server.BaseURL)
			return
		}
		redirectPage := "login.html"
		title := "Login"
		if strings.Contains(state, ":signup:") {
			redirectPage = "register.html"
			title = "Create Account"
		}
		h.handlers.render(w, redirectPage, PageData{
			Title: title,
			Flash: &FlashMessage{Type: "error", Message: "Google authentication failed. Please try again."},
		})
		return
	}

	if flow == "native" {
		h.handlers.APIV1.GoogleCallback(w, r, userInfo)
	} else if flow == "signup" {
		h.handleGoogleSignupCallback(w, r, userInfo)
	} else {
		h.handleGoogleLoginCallback(w, r, userInfo)
	}
}

// handleGoogleSignupCallback stores Google profile in a signed cookie and redirects to completion form.
func (h *AuthHandler) handleGoogleSignupCallback(w http.ResponseWriter, r *http.Request, userInfo *services.GoogleUserInfo) {
	// Create signed cookie with Google profile data
	cookieValue, err := h.signGoogleProfileCookie(userInfo)
	if err != nil {
		log.Printf("Error signing Google profile cookie: %v", err)
		h.handlers.render(w, "register.html", PageData{
			Title: "Create Account",
			Flash: &FlashMessage{Type: "error", Message: "Something went wrong. Please try again."},
		})
		return
	}

	http.SetCookie(w, &http.Cookie{
		Name:     "google_profile",
		Value:    cookieValue,
		Path:     "/",
		MaxAge:   600, // 10 minutes
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
	})

	http.Redirect(w, r, "/auth/register/complete-google", http.StatusFound)
}

// handleGoogleLoginCallback processes Google login: session creation, multi-org, or not-found.
func (h *AuthHandler) handleGoogleLoginCallback(w http.ResponseWriter, r *http.Request, userInfo *services.GoogleUserInfo) {
	result, err := h.handlers.services.Auth.LoginWithGoogle(r.Context(), userInfo.Sub, userInfo.Email)
	if err != nil {
		if err == services.ErrGoogleAccountNotFound {
			h.handlers.render(w, "login.html", PageData{
				Title: "Login",
				Flash: &FlashMessage{Type: "error", Message: "No account found for this Google identity. Please sign up first."},
			})
			return
		}
		log.Printf("Google login error: %v", err)
		h.handlers.render(w, "login.html", PageData{
			Title: "Login",
			Flash: &FlashMessage{Type: "error", Message: "Login failed. Please try again."},
		})
		return
	}

	// Handle multi-org case
	if result.RequiresOrgSelection {
		h.handlers.render(w, "login_select_org.html", PageData{
			Title: "Select Organization",
			Data: map[string]interface{}{
				"AvailableOrgs": result.AvailableOrgs,
			},
		})
		return
	}

	// Single-org case: set session cookie and redirect
	http.SetCookie(w, &http.Cookie{
		Name:     "session",
		Value:    result.SessionToken,
		Path:     "/",
		MaxAge:   int(h.handlers.cfg.App.SessionDuration / time.Second),
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
	})

	h.handlers.redirect(w, r, "/dashboard")
}

// CompleteGoogleRegisterPage renders the Google registration completion form.
// GET /auth/register/complete-google
func (h *AuthHandler) CompleteGoogleRegisterPage(w http.ResponseWriter, r *http.Request) {
	userInfo, err := h.readGoogleProfileCookie(r)
	if err != nil {
		h.handlers.render(w, "register.html", PageData{
			Title: "Create Account",
			Flash: &FlashMessage{Type: "error", Message: "Your Google sign-up session has expired. Please try again."},
		})
		return
	}

	// Recover ref parameter from cookie
	var ref string
	if refCookie, err := r.Cookie("google_auth_ref"); err == nil {
		ref = refCookie.Value
	}

	h.handlers.render(w, "register_google.html", PageData{
		Title: "Complete Registration",
		Data: map[string]interface{}{
			"email": userInfo.Email,
			"name":  userInfo.Name,
			"ref":   ref,
		},
	})
}

// CompleteGoogleRegister handles Google registration completion form submission.
// POST /auth/register/complete-google
func (h *AuthHandler) CompleteGoogleRegister(w http.ResponseWriter, r *http.Request) {
	userInfo, err := h.readGoogleProfileCookie(r)
	if err != nil {
		h.handlers.render(w, "register.html", PageData{
			Title: "Create Account",
			Flash: &FlashMessage{Type: "error", Message: "Your Google sign-up session has expired. Please try again."},
		})
		return
	}

	if err := r.ParseForm(); err != nil {
		h.handlers.error(w, r, http.StatusBadRequest, "Invalid form data")
		return
	}

	name := r.FormValue("name")
	tenantName := r.FormValue("tenant_name")
	tenantSlug := r.FormValue("tenant_slug")
	timezone := r.FormValue("timezone")

	sessionToken, err := h.handlers.services.Auth.RegisterWithGoogle(
		r.Context(), userInfo.Sub, userInfo.Email, name, tenantName, tenantSlug, timezone,
	)
	if err != nil {
		message := "Registration failed"
		switch err {
		case services.ErrEmailExists:
			message = "Email already registered"
		case services.ErrTenantExists:
			message = "Organization name already taken"
		case services.ErrInvalidEmail:
			message = "Invalid email format"
		}

		// Recover ref
		ref := r.FormValue("ref")

		h.handlers.render(w, "register_google.html", PageData{
			Title: "Complete Registration",
			Flash: &FlashMessage{Type: "error", Message: message},
			Data: map[string]interface{}{
				"email":       userInfo.Email,
				"name":        name,
				"tenant_name": tenantName,
				"tenant_slug": tenantSlug,
				"ref":         ref,
			},
		})
		return
	}

	// Clear Google profile cookie
	http.SetCookie(w, &http.Cookie{
		Name:     "google_profile",
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
	})

	// Clear ref cookie
	http.SetCookie(w, &http.Cookie{
		Name:     "google_auth_ref",
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
	})

	// Set session cookie
	http.SetCookie(w, &http.Cookie{
		Name:     "session",
		Value:    sessionToken,
		Path:     "/",
		MaxAge:   int(h.handlers.cfg.App.SessionDuration / time.Second),
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
	})

	// Track signup conversion if ref parameter indicates booking source
	ref := r.FormValue("ref")
	if ref != "" && len(ref) > 8 && ref[:8] == "booking:" {
		_ = h.handlers.repos.SignupConversion.MarkRegistered(r.Context(), userInfo.Email)
	}

	h.handlers.redirect(w, r, "/onboarding/step/1")
}

// signGoogleProfileCookie creates a signed cookie value containing Google user info.
// Format: base64(json) + "." + base64(hmac-sha256(json))
func (h *AuthHandler) signGoogleProfileCookie(userInfo *services.GoogleUserInfo) (string, error) {
	data, err := json.Marshal(userInfo)
	if err != nil {
		return "", fmt.Errorf("failed to marshal user info: %w", err)
	}

	payload := base64.URLEncoding.EncodeToString(data)

	mac := hmac.New(sha256.New, []byte(h.handlers.cfg.App.EncryptionKey))
	mac.Write(data)
	sig := base64.URLEncoding.EncodeToString(mac.Sum(nil))

	return payload + "." + sig, nil
}

// readGoogleProfileCookie reads and validates the signed Google profile cookie.
func (h *AuthHandler) readGoogleProfileCookie(r *http.Request) (*services.GoogleUserInfo, error) {
	cookie, err := r.Cookie("google_profile")
	if err != nil {
		return nil, fmt.Errorf("google profile cookie not found: %w", err)
	}

	parts := strings.SplitN(cookie.Value, ".", 2)
	if len(parts) != 2 {
		return nil, fmt.Errorf("invalid cookie format")
	}

	data, err := base64.URLEncoding.DecodeString(parts[0])
	if err != nil {
		return nil, fmt.Errorf("failed to decode payload: %w", err)
	}

	sig, err := base64.URLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil, fmt.Errorf("failed to decode signature: %w", err)
	}

	// Verify HMAC
	mac := hmac.New(sha256.New, []byte(h.handlers.cfg.App.EncryptionKey))
	mac.Write(data)
	if !hmac.Equal(sig, mac.Sum(nil)) {
		return nil, fmt.Errorf("invalid cookie signature")
	}

	var userInfo services.GoogleUserInfo
	if err := json.Unmarshal(data, &userInfo); err != nil {
		return nil, fmt.Errorf("failed to unmarshal user info: %w", err)
	}

	return &userInfo, nil
}
