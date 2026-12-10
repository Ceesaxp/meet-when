package services

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/meet-when/meet-when/internal/config"
	"github.com/meet-when/meet-when/internal/models"
	"github.com/meet-when/meet-when/internal/repository"
	"golang.org/x/crypto/bcrypt"
)

var (
	ErrInvalidCredentials     = errors.New("invalid email or password")
	ErrEmailExists            = errors.New("email already registered")
	ErrTenantExists           = errors.New("tenant slug already exists")
	ErrInvalidEmail           = errors.New("invalid email format")
	ErrWeakPassword           = errors.New("password must be at least 8 characters")
	ErrInvalidSelectionToken  = errors.New("invalid or expired selection token")
	ErrHostNotFound           = errors.New("host not found")
	ErrGoogleEmailNotVerified  = errors.New("google email is not verified")
	ErrInvalidOAuthState       = errors.New("invalid OAuth state parameter")
	ErrGoogleAccountNotFound   = errors.New("no account found for this Google identity")
)

// GoogleUserInfo contains the user profile information returned by Google's userinfo endpoint.
type GoogleUserInfo struct {
	Sub           string `json:"sub"`
	Email         string `json:"email"`
	EmailVerified bool   `json:"email_verified"`
	Name          string `json:"name"`
}

// SelectionTokenExpiry is the duration for which selection tokens are valid
const SelectionTokenExpiry = 5 * time.Minute

// AuthService handles authentication operations
type AuthService struct {
	cfg      *config.Config
	repos    *repository.Repositories
	session  *SessionService
	auditLog *AuditLogService
}

// NewAuthService creates a new auth service
func NewAuthService(cfg *config.Config, repos *repository.Repositories, session *SessionService, auditLog *AuditLogService) *AuthService {
	return &AuthService{
		cfg:      cfg,
		repos:    repos,
		session:  session,
		auditLog: auditLog,
	}
}

// RegisterInput represents the registration request
type RegisterInput struct {
	TenantName string
	TenantSlug string
	Name       string
	Email      string
	Password   string
	Timezone   string
}

// RegisterResult represents the registration result
type RegisterResult struct {
	Tenant       *models.Tenant
	Host         *models.Host
	SessionToken string
}

// Register creates a new tenant and host
func (s *AuthService) Register(ctx context.Context, input RegisterInput) (*RegisterResult, error) {
	// Validate email
	if !isValidEmail(input.Email) {
		return nil, ErrInvalidEmail
	}

	// Validate password
	if len(input.Password) < 8 {
		return nil, ErrWeakPassword
	}

	// Normalize slug
	slug := slugify(input.TenantSlug)
	if slug == "" {
		slug = slugify(input.TenantName)
	}

	// Check if tenant exists
	existing, err := s.repos.Tenant.GetBySlug(ctx, slug)
	if err != nil {
		return nil, err
	}
	if existing != nil {
		return nil, ErrTenantExists
	}

	// Create tenant
	now := models.Now()
	tenant := &models.Tenant{
		ID:        uuid.New().String(),
		Slug:      slug,
		Name:      input.TenantName,
		CreatedAt: now,
		UpdatedAt: now,
	}

	if err := s.repos.Tenant.Create(ctx, tenant); err != nil {
		return nil, err
	}

	// Hash password
	hashedPassword, err := bcrypt.GenerateFromPassword([]byte(input.Password), bcrypt.DefaultCost)
	if err != nil {
		return nil, err
	}

	// Default timezone
	timezone := input.Timezone
	if timezone == "" {
		timezone = s.cfg.App.DefaultTimezone
	}

	// Create host
	hostSlug := slugify(input.Name)
	if hostSlug == "" {
		hostSlug = strings.Split(input.Email, "@")[0]
		hostSlug = slugify(hostSlug)
	}

	host := &models.Host{
		ID:           uuid.New().String(),
		TenantID:     tenant.ID,
		Email:        strings.ToLower(input.Email),
		PasswordHash: string(hashedPassword),
		Name:         input.Name,
		Slug:         hostSlug,
		Timezone:     timezone,
		IsAdmin:      true, // First user is admin
		CreatedAt:    now,
		UpdatedAt:    now,
	}

	if err := s.repos.Host.Create(ctx, host); err != nil {
		return nil, err
	}

	// Create default working hours (Mon-Fri 9:00-17:00)
	defaultHours := createDefaultWorkingHours(host.ID)
	if err := s.repos.WorkingHours.SetForHost(ctx, host.ID, defaultHours); err != nil {
		return nil, err
	}

	// Create session
	sessionToken, err := s.session.CreateSession(ctx, host.ID)
	if err != nil {
		return nil, err
	}

	// Audit log
	s.auditLog.Log(ctx, tenant.ID, &host.ID, "host.registered", "host", host.ID, nil, "")

	return &RegisterResult{
		Tenant:       tenant,
		Host:         host,
		SessionToken: sessionToken,
	}, nil
}

// LoginInput represents the login request
type LoginInput struct {
	TenantSlug string
	Email      string
	Password   string
}

// SimplifiedLoginInput represents the simplified login request (email + password only)
type SimplifiedLoginInput struct {
	Email    string
	Password string
}

// OrgOption represents an organization option for multi-org users
type OrgOption struct {
	TenantID       string
	TenantSlug     string
	TenantName     string
	HostID         string
	SelectionToken string // Token to use when selecting this org
}

// SimplifiedLoginResult represents the result of a simplified login attempt
type SimplifiedLoginResult struct {
	RequiresOrgSelection bool           // True if user has multiple orgs and must select one
	AvailableOrgs        []OrgOption    // Populated when RequiresOrgSelection is true
	SelectionToken       string         // Token for completing org selection (when RequiresOrgSelection is true)
	SessionToken         string         // Populated when single org match (direct login)
	Host                 *models.Host   // Populated when single org match
	Tenant               *models.Tenant // Populated when single org match
}

// GoogleLoginResult represents the result of a Google login attempt.
type GoogleLoginResult struct {
	RequiresOrgSelection bool           // True if user has multiple orgs and must select one
	AvailableOrgs        []OrgOption    // Populated when RequiresOrgSelection is true
	SessionToken         string         // Populated when single match (direct login)
	Host                 *models.Host   // Populated when single match
	Tenant               *models.Tenant // Populated when single match
	Linked               bool           // True if Google identity was auto-linked to an existing email account
}

// Login authenticates a user
func (s *AuthService) Login(ctx context.Context, input LoginInput) (*HostWithTenant, string, error) {
	// Get tenant
	tenant, err := s.repos.Tenant.GetBySlug(ctx, input.TenantSlug)
	if err != nil {
		return nil, "", err
	}
	if tenant == nil {
		return nil, "", ErrInvalidCredentials
	}

	// Get host
	host, err := s.repos.Host.GetByEmail(ctx, tenant.ID, strings.ToLower(input.Email))
	if err != nil {
		return nil, "", err
	}
	if host == nil {
		return nil, "", ErrInvalidCredentials
	}

	// Google-only accounts have no password — reject with same error to avoid leaking info
	if host.PasswordHash == "" {
		return nil, "", ErrInvalidCredentials
	}

	// Check password
	if err := bcrypt.CompareHashAndPassword([]byte(host.PasswordHash), []byte(input.Password)); err != nil {
		return nil, "", ErrInvalidCredentials
	}

	// Create session
	sessionToken, err := s.session.CreateSession(ctx, host.ID)
	if err != nil {
		return nil, "", err
	}

	// Audit log
	s.auditLog.Log(ctx, tenant.ID, &host.ID, "host.login", "host", host.ID, nil, "")

	return &HostWithTenant{
		Host:   host,
		Tenant: tenant,
	}, sessionToken, nil
}

// SimplifiedLogin authenticates a user with just email and password (no org required).
// If the email exists in multiple organizations, it returns RequiresOrgSelection=true
// with the list of available orgs. If single org, it creates a session directly.
func (s *AuthService) SimplifiedLogin(ctx context.Context, input SimplifiedLoginInput) (*SimplifiedLoginResult, error) {
	email := strings.ToLower(input.Email)

	// Get all hosts with this email across all tenants
	hosts, err := s.repos.Host.GetAllByEmail(ctx, email)
	if err != nil {
		return nil, err
	}

	// Timing attack prevention: always perform a bcrypt comparison even if no hosts found
	// This ensures consistent response time regardless of whether the email exists
	dummyHash := "$2a$10$dummy.hash.for.timing.attack.prevention.placeholder"
	if len(hosts) == 0 {
		bcrypt.CompareHashAndPassword([]byte(dummyHash), []byte(input.Password))
		return nil, ErrInvalidCredentials
	}

	// Check password against each host and collect valid matches.
	// Skip hosts with empty password_hash (Google-only accounts).
	var validHosts []*models.Host
	didBcrypt := false
	for _, host := range hosts {
		if host.PasswordHash == "" {
			continue // Google-only account — skip password check
		}
		didBcrypt = true
		if err := bcrypt.CompareHashAndPassword([]byte(host.PasswordHash), []byte(input.Password)); err == nil {
			validHosts = append(validHosts, host)
		}
	}

	// Timing attack prevention: if no bcrypt comparison was performed (all accounts are
	// Google-only), do a dummy comparison to maintain constant response time.
	if !didBcrypt {
		bcrypt.CompareHashAndPassword([]byte(dummyHash), []byte(input.Password))
	}

	// No valid matches (wrong password for all accounts, or all are Google-only)
	if len(validHosts) == 0 {
		return nil, ErrInvalidCredentials
	}

	// Single valid match: create session and return directly
	if len(validHosts) == 1 {
		host := validHosts[0]

		// Get tenant for this host
		tenant, err := s.repos.Tenant.GetByID(ctx, host.TenantID)
		if err != nil {
			return nil, err
		}
		if tenant == nil {
			return nil, ErrInvalidCredentials
		}

		// Create session
		sessionToken, err := s.session.CreateSession(ctx, host.ID)
		if err != nil {
			return nil, err
		}

		// Audit log
		s.auditLog.Log(ctx, tenant.ID, &host.ID, "host.login", "host", host.ID, nil, "")

		return &SimplifiedLoginResult{
			RequiresOrgSelection: false,
			SessionToken:         sessionToken,
			Host:                 host,
			Tenant:               tenant,
		}, nil
	}

	// Multiple valid matches: return org selection required
	var availableOrgs []OrgOption
	for _, host := range validHosts {
		tenant, err := s.repos.Tenant.GetByID(ctx, host.TenantID)
		if err != nil {
			return nil, err
		}
		if tenant == nil {
			continue // Skip hosts with missing tenants
		}

		// Generate a selection token for this org option
		selectionToken, err := s.generateSelectionToken(host.ID)
		if err != nil {
			return nil, err
		}

		availableOrgs = append(availableOrgs, OrgOption{
			TenantID:       tenant.ID,
			TenantSlug:     tenant.Slug,
			TenantName:     tenant.Name,
			HostID:         host.ID,
			SelectionToken: selectionToken,
		})
	}

	return &SimplifiedLoginResult{
		RequiresOrgSelection: true,
		AvailableOrgs:        availableOrgs,
	}, nil
}

// Helper functions

func isValidEmail(email string) bool {
	re := regexp.MustCompile(`^[a-zA-Z0-9._%+-]+@[a-zA-Z0-9.-]+\.[a-zA-Z]{2,}$`)
	return re.MatchString(email)
}

func slugify(s string) string {
	s = strings.ToLower(s)
	s = strings.TrimSpace(s)
	re := regexp.MustCompile(`[^a-z0-9]+`)
	s = re.ReplaceAllString(s, "-")
	s = strings.Trim(s, "-")
	return s
}

func generateToken(length int) (string, error) {
	bytes := make([]byte, length)
	if _, err := rand.Read(bytes); err != nil {
		return "", err
	}
	return hex.EncodeToString(bytes), nil
}

func createDefaultWorkingHours(hostID string) []*models.WorkingHours {
	now := models.Now()
	var hours []*models.WorkingHours

	// Monday (1) through Friday (5)
	for day := 1; day <= 5; day++ {
		hours = append(hours, &models.WorkingHours{
			ID:        uuid.New().String(),
			HostID:    hostID,
			DayOfWeek: day,
			StartTime: "09:00",
			EndTime:   "17:00",
			IsEnabled: true,
			CreatedAt: now,
			UpdatedAt: now,
		})
	}

	return hours
}

// RegisterWithGoogle creates a new tenant and host using Google identity (no password).
func (s *AuthService) RegisterWithGoogle(ctx context.Context, googleID, email, name, tenantName, tenantSlug, timezone string) (string, error) {
	// Normalize email
	email = strings.ToLower(email)

	// Validate email
	if !isValidEmail(email) {
		return "", ErrInvalidEmail
	}

	// Normalize slug
	slug := slugify(tenantSlug)
	if slug == "" {
		slug = slugify(tenantName)
	}

	// Check if tenant exists
	existing, err := s.repos.Tenant.GetBySlug(ctx, slug)
	if err != nil {
		return "", err
	}
	if existing != nil {
		return "", ErrTenantExists
	}

	// Create tenant
	now := models.Now()
	tenant := &models.Tenant{
		ID:        uuid.New().String(),
		Slug:      slug,
		Name:      tenantName,
		CreatedAt: now,
		UpdatedAt: now,
	}

	if err := s.repos.Tenant.Create(ctx, tenant); err != nil {
		return "", err
	}

	// Default timezone
	if timezone == "" {
		timezone = s.cfg.App.DefaultTimezone
	}

	// Create host slug from name or email
	hostSlug := slugify(name)
	if hostSlug == "" {
		hostSlug = strings.Split(email, "@")[0]
		hostSlug = slugify(hostSlug)
	}

	// Create host with Google identity, no password
	host := &models.Host{
		ID:           uuid.New().String(),
		TenantID:     tenant.ID,
		Email:        email,
		PasswordHash: "",
		Name:         name,
		Slug:         hostSlug,
		Timezone:     timezone,
		IsAdmin:      true,
		GoogleID:     &googleID,
		GoogleEmail:  &email,
		CreatedAt:    now,
		UpdatedAt:    now,
	}

	if err := s.repos.Host.Create(ctx, host); err != nil {
		return "", err
	}

	// Create default working hours (Mon-Fri 9:00-17:00)
	defaultHours := createDefaultWorkingHours(host.ID)
	if err := s.repos.WorkingHours.SetForHost(ctx, host.ID, defaultHours); err != nil {
		return "", err
	}

	// Create session
	sessionToken, err := s.session.CreateSession(ctx, host.ID)
	if err != nil {
		return "", err
	}

	// Audit log
	s.auditLog.Log(ctx, tenant.ID, &host.ID, "host.registered", "host", host.ID, models.JSONMap{"method": "google"}, "")

	return sessionToken, nil
}

// LoginWithGoogle handles Google-based login, including auto-linking by email and multi-org support.
func (s *AuthService) LoginWithGoogle(ctx context.Context, googleID, email string) (*GoogleLoginResult, error) {
	email = strings.ToLower(email)

	// Step 1: Look up hosts by google_id first
	hosts, err := s.repos.Host.GetByGoogleID(ctx, googleID)
	if err != nil {
		return nil, err
	}

	// Google ID matched one or more hosts
	if len(hosts) == 1 {
		// Single match: create session directly
		host := hosts[0]
		tenant, err := s.repos.Tenant.GetByID(ctx, host.TenantID)
		if err != nil {
			return nil, err
		}
		if tenant == nil {
			return nil, ErrInvalidCredentials
		}

		sessionToken, err := s.session.CreateSession(ctx, host.ID)
		if err != nil {
			return nil, err
		}

		s.auditLog.Log(ctx, tenant.ID, &host.ID, "host.login", "host", host.ID, models.JSONMap{"method": "google"}, "")

		return &GoogleLoginResult{
			SessionToken: sessionToken,
			Host:         host,
			Tenant:       tenant,
		}, nil
	}

	if len(hosts) > 1 {
		// Multiple matches (multi-org): generate selection tokens
		var availableOrgs []OrgOption
		for _, host := range hosts {
			tenant, err := s.repos.Tenant.GetByID(ctx, host.TenantID)
			if err != nil {
				return nil, err
			}
			if tenant == nil {
				continue
			}

			selectionToken, err := s.generateSelectionToken(host.ID)
			if err != nil {
				return nil, err
			}

			availableOrgs = append(availableOrgs, OrgOption{
				TenantID:       tenant.ID,
				TenantSlug:     tenant.Slug,
				TenantName:     tenant.Name,
				HostID:         host.ID,
				SelectionToken: selectionToken,
			})
		}

		return &GoogleLoginResult{
			RequiresOrgSelection: true,
			AvailableOrgs:        availableOrgs,
		}, nil
	}

	// Step 2: No match by google_id — check if host exists with same email
	emailHosts, err := s.repos.Host.GetAllByEmail(ctx, email)
	if err != nil {
		return nil, err
	}

	if len(emailHosts) == 0 {
		return nil, ErrGoogleAccountNotFound
	}

	// Auto-link: link Google identity to the first email match and create session
	// For multi-org email matches, link the first and let user re-login to access others
	host := emailHosts[0]
	if err := s.repos.Host.LinkGoogleIdentity(ctx, host.ID, googleID, email); err != nil {
		return nil, fmt.Errorf("failed to link google identity: %w", err)
	}

	// If there are multiple email matches, link all of them
	for _, h := range emailHosts[1:] {
		if err := s.repos.Host.LinkGoogleIdentity(ctx, h.ID, googleID, email); err != nil {
			log.Printf("Warning: failed to link google identity for host %s: %v", h.ID, err)
		}
	}

	if len(emailHosts) == 1 {
		// Single email match: create session directly
		tenant, err := s.repos.Tenant.GetByID(ctx, host.TenantID)
		if err != nil {
			return nil, err
		}
		if tenant == nil {
			return nil, ErrInvalidCredentials
		}

		sessionToken, err := s.session.CreateSession(ctx, host.ID)
		if err != nil {
			return nil, err
		}

		s.auditLog.Log(ctx, tenant.ID, &host.ID, "host.login", "host", host.ID, models.JSONMap{"method": "google"}, "")

		return &GoogleLoginResult{
			SessionToken: sessionToken,
			Host:         host,
			Tenant:       tenant,
			Linked:       true,
		}, nil
	}

	// Multiple email matches: generate selection tokens (after linking all)
	var availableOrgs []OrgOption
	for _, h := range emailHosts {
		tenant, err := s.repos.Tenant.GetByID(ctx, h.TenantID)
		if err != nil {
			return nil, err
		}
		if tenant == nil {
			continue
		}

		selectionToken, err := s.generateSelectionToken(h.ID)
		if err != nil {
			return nil, err
		}

		availableOrgs = append(availableOrgs, OrgOption{
			TenantID:       tenant.ID,
			TenantSlug:     tenant.Slug,
			TenantName:     tenant.Name,
			HostID:         h.ID,
			SelectionToken: selectionToken,
		})
	}

	return &GoogleLoginResult{
		RequiresOrgSelection: true,
		AvailableOrgs:        availableOrgs,
		Linked:               true,
	}, nil
}

// GetTenantBySlug retrieves a tenant by slug
func (s *AuthService) GetTenantBySlug(ctx context.Context, slug string) (*models.Tenant, error) {
	return s.repos.Tenant.GetBySlug(ctx, slug)
}

// GetHostBySlug retrieves a host by tenant ID and slug
func (s *AuthService) GetHostBySlug(ctx context.Context, tenantID, slug string) (*models.Host, error) {
	return s.repos.Host.GetBySlug(ctx, tenantID, slug)
}

// GetHostByID retrieves a host by ID
func (s *AuthService) GetHostByID(ctx context.Context, id string) (*models.Host, error) {
	return s.repos.Host.GetByID(ctx, id)
}

// UpdateHost updates a host's profile
func (s *AuthService) UpdateHost(ctx context.Context, host *models.Host) error {
	return s.repos.Host.Update(ctx, host)
}

// GetGoogleAuthURL generates a Google OAuth authorization URL with CSRF protection.
// The flow parameter should be "signup" or "login" to indicate the auth context.
// Returns the authorization URL, a CSRF nonce for verification, and any error.
func (s *AuthService) GetGoogleAuthURL(flow string) (string, string, error) {
	// Generate cryptographically random nonce (16 bytes, hex encoded = 32 chars)
	nonce, err := generateToken(16)
	if err != nil {
		return "", "", fmt.Errorf("failed to generate nonce: %w", err)
	}

	// State encodes flow context plus CSRF nonce: "auth:{flow}:{nonce}"
	state := fmt.Sprintf("auth:%s:%s", flow, nonce)

	// Redirect URL derived from APP_BASE_URL config
	redirectURL := s.cfg.App.BaseURL + "/auth/google/auth-callback"

	// Build Google OAuth URL with OpenID Connect scopes
	params := url.Values{
		"client_id":     {s.cfg.OAuth.Google.ClientID},
		"redirect_uri":  {redirectURL},
		"response_type": {"code"},
		"scope":         {"openid email profile"},
		"state":         {state},
		"prompt":        {"select_account"},
	}
	authURL := "https://accounts.google.com/o/oauth2/v2/auth?" + params.Encode()

	return authURL, nonce, nil
}

// googleAuthTokenResponse represents the token response from Google's OAuth token endpoint.
type googleAuthTokenResponse struct {
	AccessToken string `json:"access_token"`
	IDToken     string `json:"id_token"`
	ExpiresIn   int    `json:"expires_in"`
	TokenType   string `json:"token_type"`
}

// HandleGoogleCallback exchanges an authorization code for tokens, fetches user info,
// and validates the CSRF nonce. Returns the user info, the flow string (signup or login),
// and any error.
func (s *AuthService) HandleGoogleCallback(code, state, expectedNonce string) (*GoogleUserInfo, string, error) {
	// Parse state: "auth:{flow}:{nonce}"
	parts := strings.Split(state, ":")
	if len(parts) != 3 || parts[0] != "auth" {
		return nil, "", ErrInvalidOAuthState
	}
	flow := parts[1]
	nonce := parts[2]

	// Validate flow
	if flow != "signup" && flow != "login" && flow != "native" {
		return nil, "", ErrInvalidOAuthState
	}

	// Validate CSRF nonce
	if nonce != expectedNonce {
		return nil, "", ErrInvalidOAuthState
	}

	// Exchange authorization code for tokens
	tokens, err := s.exchangeGoogleAuthCode(code)
	if err != nil {
		return nil, "", fmt.Errorf("google token exchange failed: %w", err)
	}

	// Fetch user info from Google's userinfo endpoint
	userInfo, err := s.fetchGoogleUserInfo(tokens.AccessToken)
	if err != nil {
		return nil, "", fmt.Errorf("failed to fetch google user info: %w", err)
	}

	// Only accept users with verified email
	if !userInfo.EmailVerified {
		return nil, "", ErrGoogleEmailNotVerified
	}

	return userInfo, flow, nil
}

// exchangeGoogleAuthCode exchanges an authorization code for tokens via Google's token endpoint.
func (s *AuthService) exchangeGoogleAuthCode(code string) (*googleAuthTokenResponse, error) {
	redirectURL := s.cfg.App.BaseURL + "/auth/google/auth-callback"

	data := url.Values{
		"code":          {code},
		"client_id":     {s.cfg.OAuth.Google.ClientID},
		"client_secret": {s.cfg.OAuth.Google.ClientSecret},
		"redirect_uri":  {redirectURL},
		"grant_type":    {"authorization_code"},
	}

	resp, err := http.Post(
		"https://oauth2.googleapis.com/token",
		"application/x-www-form-urlencoded",
		strings.NewReader(data.Encode()),
	)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err := resp.Body.Close(); err != nil {
			log.Printf("Error closing response body: %v", err)
		}
	}()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("token exchange failed: %s", string(body))
	}

	var tokens googleAuthTokenResponse
	if err := json.NewDecoder(resp.Body).Decode(&tokens); err != nil {
		return nil, err
	}

	return &tokens, nil
}

// fetchGoogleUserInfo fetches the user's profile from Google's userinfo endpoint.
func (s *AuthService) fetchGoogleUserInfo(accessToken string) (*GoogleUserInfo, error) {
	req, err := http.NewRequest("GET", "https://www.googleapis.com/oauth2/v3/userinfo", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err := resp.Body.Close(); err != nil {
			log.Printf("Error closing response body: %v", err)
		}
	}()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("userinfo request failed: %s", string(body))
	}

	var userInfo GoogleUserInfo
	if err := json.NewDecoder(resp.Body).Decode(&userInfo); err != nil {
		return nil, err
	}

	return &userInfo, nil
}

// CompleteOnboarding marks a host's onboarding as complete
func (s *AuthService) CompleteOnboarding(ctx context.Context, hostID string) error {
	return s.repos.Host.UpdateOnboardingCompleted(ctx, hostID, true)
}

// generateSelectionToken creates a short-lived cryptographically signed token for org selection.
// The token format is: base64(hostID:expiry:signature)
// This approach doesn't require storing tokens in a database - the signature validates authenticity.
func (s *AuthService) generateSelectionToken(hostID string) (string, error) {
	expiry := time.Now().Add(SelectionTokenExpiry).Unix()
	payload := fmt.Sprintf("%s:%d", hostID, expiry)

	// Create HMAC signature using the encryption key
	mac := hmac.New(sha256.New, []byte(s.cfg.App.EncryptionKey))
	mac.Write([]byte(payload))
	signature := hex.EncodeToString(mac.Sum(nil))

	// Combine payload and signature
	token := fmt.Sprintf("%s:%s", payload, signature)
	return base64.URLEncoding.EncodeToString([]byte(token)), nil
}

// validateSelectionToken validates a selection token and returns the host ID if valid.
// Returns an error if the token is invalid, expired, or tampered with.
func (s *AuthService) validateSelectionToken(token string) (string, error) {
	// Decode the base64 token
	decoded, err := base64.URLEncoding.DecodeString(token)
	if err != nil {
		return "", ErrInvalidSelectionToken
	}

	// Parse the token parts: hostID:expiry:signature
	parts := strings.Split(string(decoded), ":")
	if len(parts) != 3 {
		return "", ErrInvalidSelectionToken
	}

	hostID := parts[0]
	expiryStr := parts[1]
	providedSignature := parts[2]

	// Validate expiry
	expiry, err := strconv.ParseInt(expiryStr, 10, 64)
	if err != nil {
		return "", ErrInvalidSelectionToken
	}
	if time.Now().Unix() > expiry {
		return "", ErrInvalidSelectionToken
	}

	// Verify signature
	payload := fmt.Sprintf("%s:%s", hostID, expiryStr)
	mac := hmac.New(sha256.New, []byte(s.cfg.App.EncryptionKey))
	mac.Write([]byte(payload))
	expectedSignature := hex.EncodeToString(mac.Sum(nil))

	if !hmac.Equal([]byte(providedSignature), []byte(expectedSignature)) {
		return "", ErrInvalidSelectionToken
	}

	return hostID, nil
}

// CompleteOrgSelectionInput represents the input for completing org selection
type CompleteOrgSelectionInput struct {
	HostID         string
	SelectionToken string
}

// CompleteOrgSelection completes the login flow after a user selects their organization.
// It validates the selection token to ensure the request is legitimate (not enumeration attack).
func (s *AuthService) CompleteOrgSelection(ctx context.Context, input CompleteOrgSelectionInput) (*HostWithTenant, string, error) {
	// Validate the selection token
	tokenHostID, err := s.validateSelectionToken(input.SelectionToken)
	if err != nil {
		return nil, "", err
	}

	// The host ID in the token must match the requested host ID
	// This prevents using a valid token for one host to access a different host
	if tokenHostID != input.HostID {
		return nil, "", ErrInvalidSelectionToken
	}

	// Get the host
	host, err := s.repos.Host.GetByID(ctx, input.HostID)
	if err != nil {
		return nil, "", err
	}
	if host == nil {
		return nil, "", ErrHostNotFound
	}

	// Get the tenant
	tenant, err := s.repos.Tenant.GetByID(ctx, host.TenantID)
	if err != nil {
		return nil, "", err
	}
	if tenant == nil {
		return nil, "", ErrInvalidCredentials
	}

	// Create session
	sessionToken, err := s.session.CreateSession(ctx, host.ID)
	if err != nil {
		return nil, "", err
	}

	// Audit log
	s.auditLog.Log(ctx, tenant.ID, &host.ID, "host.login", "host", host.ID, models.JSONMap{"method": "org_selection"}, "")

	return &HostWithTenant{
		Host:   host,
		Tenant: tenant,
	}, sessionToken, nil
}
