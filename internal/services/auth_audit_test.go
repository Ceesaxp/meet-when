package services

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/meet-when/meet-when/internal/config"
	"github.com/meet-when/meet-when/internal/models"
	"github.com/meet-when/meet-when/internal/repository"
)

func newAuditTestAuthService(t *testing.T) (*AuthService, *repository.Repositories) {
	t.Helper()
	_, repos, cleanup := setupTestRepos(t)
	t.Cleanup(cleanup)

	cfg := &config.Config{App: config.AppConfig{
		SessionDuration: time.Hour,
		DefaultTimezone: "UTC",
		EncryptionKey:   "test-encryption-key-0123456789abcdef",
	}}
	return NewAuthService(cfg, repos, NewSessionService(cfg, repos), NewAuditLogService(repos)), repos
}

// latestAuditLog waits for, then returns, the newest audit row with the given
// action for the tenant. AuditLogService.Log writes asynchronously, so poll.
func latestAuditLog(t *testing.T, repos *repository.Repositories, tenantID, action string) *models.AuditLog {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		logs, err := repos.AuditLog.GetByTenantID(context.Background(), tenantID, 100, 0)
		if err != nil {
			t.Fatalf("GetByTenantID: %v", err)
		}
		for _, l := range logs {
			if l.Action == action {
				return l // rows are newest-first
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("no audit log with action %q for tenant %s after 2s (got %d rows)", action, tenantID, len(logs))
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// assertAuditLogIPAndMethod checks the IP column holds a valid INET value
// (empty → NULL, or a parseable IP) and the method lives in details.
func assertAuditLogIPAndMethod(t *testing.T, entry *models.AuditLog, wantMethod string) {
	t.Helper()
	if entry.IPAddress != "" && net.ParseIP(entry.IPAddress) == nil {
		t.Errorf("audit log %q IPAddress = %q, want empty or a valid IP (Postgres INET rejects it)", entry.Action, entry.IPAddress)
	}
	if got, _ := entry.Details["method"].(string); got != wantMethod {
		t.Errorf("audit log %q Details[\"method\"] = %v, want %q", entry.Action, entry.Details["method"], wantMethod)
	}
}

func registerGoogleHost(t *testing.T, auth *AuthService, repos *repository.Repositories, googleID, email, slug string) (*models.Tenant, *models.Host) {
	t.Helper()
	ctx := context.Background()
	if _, err := auth.RegisterWithGoogle(ctx, googleID, email, "Test User", "Acme "+slug, slug, ""); err != nil {
		t.Fatalf("RegisterWithGoogle: %v", err)
	}
	tenant, err := repos.Tenant.GetBySlug(ctx, slug)
	if err != nil || tenant == nil {
		t.Fatalf("GetBySlug(%s): %v (tenant=%v)", slug, err, tenant)
	}
	hosts, err := repos.Host.GetAllByEmail(ctx, email)
	if err != nil {
		t.Fatalf("GetAllByEmail: %v", err)
	}
	for _, h := range hosts {
		if h.TenantID == tenant.ID {
			return tenant, h
		}
	}
	t.Fatalf("host for %s not found in tenant %s", email, slug)
	return nil, nil
}

func TestRegisterWithGoogle_shouldAuditWithValidIPAndGoogleMethod(t *testing.T) {
	auth, repos := newAuditTestAuthService(t)
	tenant, _ := registerGoogleHost(t, auth, repos, "gid-1", "reg@example.com", "reg-org")

	assertAuditLogIPAndMethod(t, latestAuditLog(t, repos, tenant.ID, "host.registered"), "google")
}

func TestLoginWithGoogle_byGoogleID_shouldAuditWithValidIPAndGoogleMethod(t *testing.T) {
	auth, repos := newAuditTestAuthService(t)
	tenant, _ := registerGoogleHost(t, auth, repos, "gid-2", "login@example.com", "login-org")

	if _, err := auth.LoginWithGoogle(context.Background(), "gid-2", "login@example.com"); err != nil {
		t.Fatalf("LoginWithGoogle: %v", err)
	}

	assertAuditLogIPAndMethod(t, latestAuditLog(t, repos, tenant.ID, "host.login"), "google")
}

func TestLoginWithGoogle_byEmailAutoLink_shouldAuditWithValidIPAndGoogleMethod(t *testing.T) {
	auth, repos := newAuditTestAuthService(t)
	tenant, _ := registerGoogleHost(t, auth, repos, "gid-old", "link@example.com", "link-org")

	result, err := auth.LoginWithGoogle(context.Background(), "gid-new", "link@example.com")
	if err != nil {
		t.Fatalf("LoginWithGoogle: %v", err)
	}
	if !result.Linked {
		t.Fatalf("expected email auto-link path (Linked=true), got %+v", result)
	}

	assertAuditLogIPAndMethod(t, latestAuditLog(t, repos, tenant.ID, "host.login"), "google")
}

func TestCompleteOrgSelection_shouldAuditWithValidIPAndOrgSelectionMethod(t *testing.T) {
	auth, repos := newAuditTestAuthService(t)
	tenant, host := registerGoogleHost(t, auth, repos, "gid-3", "org@example.com", "org-org")

	token, err := auth.generateSelectionToken(host.ID)
	if err != nil {
		t.Fatalf("generateSelectionToken: %v", err)
	}
	if _, _, err := auth.CompleteOrgSelection(context.Background(), CompleteOrgSelectionInput{
		HostID:         host.ID,
		SelectionToken: token,
	}); err != nil {
		t.Fatalf("CompleteOrgSelection: %v", err)
	}

	assertAuditLogIPAndMethod(t, latestAuditLog(t, repos, tenant.ID, "host.login"), "org_selection")
}
