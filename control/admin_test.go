package control

import (
	"context"
	"net/http"
	"path/filepath"
	"testing"
	"time"
)

func TestAdminAuthorizationAndAllowlistManagement(t *testing.T) {
	env := newTestEnv(t)
	response := env.do(t, env.client(t), http.MethodGet, "/api/admin/users", nil)
	requireStatus(t, response, http.StatusUnauthorized)
	user := env.createAccount(t, "ordinary@padstack.co.uk")
	response = env.do(t, user.Client, http.MethodGet, "/api/admin/users", nil)
	requireStatus(t, response, http.StatusForbidden)
	admin := env.admin(t)

	response = env.do(t, admin.Client, http.MethodGet, "/api/admin/allow/domains", nil)
	requireStatus(t, response, http.StatusOK)
	domains := decodeResponse[struct {
		Domains []string `json:"domains"`
	}](t, response)
	if len(domains.Domains) != 2 {
		t.Fatalf("unexpected default domains: %+v", domains.Domains)
	}
	response = env.do(t, admin.Client, http.MethodPost, "/api/admin/allow/domains", map[string]string{"domain": "Example.ORG"})
	requireStatus(t, response, http.StatusCreated)
	if got := decodeResponse[domainEntry](t, response).Domain; got != "example.org" {
		t.Fatalf("domain not normalized: %s", got)
	}
	response = env.do(t, admin.Client, http.MethodPost, "/api/admin/allow/domains", map[string]string{"domain": "example.org"})
	requireStatus(t, response, http.StatusOK)
	requireStatus(t, env.register(t, env.client(t), "new@example.org"), http.StatusAccepted)
	response = env.do(t, admin.Client, http.MethodDelete, "/api/admin/allow/domains/example.org", nil)
	requireStatus(t, response, http.StatusNoContent)
	before := env.mailCount(t)
	requireStatus(t, env.register(t, env.client(t), "denied@example.org"), http.StatusAccepted)
	if env.mailCount(t) != before {
		t.Fatal("removed domain still permits registration")
	}

	response = env.do(t, admin.Client, http.MethodPost, "/api/admin/allow/emails", map[string]string{"email": "Person@Outside.invalid"})
	requireStatus(t, response, http.StatusCreated)
	if got := decodeResponse[emailEntry](t, response).Email; got != "Person@outside.invalid" {
		t.Fatalf("email not normalized: %s", got)
	}
	requireStatus(t, env.register(t, env.client(t), "Person@Outside.invalid"), http.StatusAccepted)
	response = env.do(t, admin.Client, http.MethodGet, "/api/admin/allow/emails", nil)
	requireStatus(t, response, http.StatusOK)
	response = env.do(t, admin.Client, http.MethodDelete, "/api/admin/allow/emails/Person@outside.invalid", nil)
	requireStatus(t, response, http.StatusNoContent)
	before = env.mailCount(t)
	requireStatus(t, env.register(t, env.client(t), "other@outside.invalid"), http.StatusAccepted)
	if env.mailCount(t) != before {
		t.Fatal("individual allowlist unexpectedly allowed a whole domain")
	}
}

func TestAdminUserActivationSuspensionAndAdminRules(t *testing.T) {
	env := newTestEnv(t)
	admin := env.admin(t)
	account := env.createAccount(t, "managed@padstack.co.uk")
	pendingEmail := "pending-admin@padstack.co.uk"
	requireStatus(t, env.register(t, env.client(t), pendingEmail), http.StatusAccepted)

	response := env.do(t, admin.Client, http.MethodGet, "/api/admin/users", nil)
	requireStatus(t, response, http.StatusOK)
	list := decodeResponse[struct {
		Users []User `json:"users"`
	}](t, response)
	var pending User
	for _, candidate := range list.Users {
		if candidate.Email == pendingEmail {
			pending = candidate
		}
	}
	if pending.ID == "" || pending.Status != "pending" {
		t.Fatalf("pending user not listed: %+v", list.Users)
	}
	response = env.do(t, admin.Client, http.MethodPatch, "/api/admin/users/"+pending.ID, map[string]any{"admin": true})
	requireStatus(t, response, http.StatusConflict)
	response = env.do(t, admin.Client, http.MethodPatch, "/api/admin/users/"+pending.ID, map[string]any{"status": "active"})
	requireStatus(t, response, http.StatusOK)
	_, response = env.login(t, pendingEmail, testPassword)
	requireStatus(t, response, http.StatusOK)

	response = env.do(t, admin.Client, http.MethodPatch, "/api/admin/users/"+account.User.ID, map[string]any{"status": "suspended"})
	requireStatus(t, response, http.StatusOK)
	requireStatus(t, env.do(t, account.Client, http.MethodGet, "/api/auth/me", nil), http.StatusUnauthorized)
	_, response = env.login(t, account.Email, account.Password)
	requireStatus(t, response, http.StatusUnauthorized)
	response = env.do(t, admin.Client, http.MethodPatch, "/api/admin/users/"+account.User.ID, map[string]any{"status": "active"})
	requireStatus(t, response, http.StatusOK)
	account.Client, response = env.login(t, account.Email, account.Password)
	requireStatus(t, response, http.StatusOK)

	response = env.do(t, admin.Client, http.MethodPatch, "/api/admin/users/"+admin.User.ID, map[string]any{"admin": false})
	requireStatus(t, response, http.StatusConflict)
	response = env.do(t, admin.Client, http.MethodPatch, "/api/admin/users/"+admin.User.ID, map[string]any{"status": "suspended"})
	requireStatus(t, response, http.StatusConflict)

	response = env.do(t, admin.Client, http.MethodPatch, "/api/admin/users/"+account.User.ID, map[string]any{"admin": true})
	requireStatus(t, response, http.StatusOK)
	if !decodeResponse[User](t, response).Admin {
		t.Fatal("admin grant was not returned")
	}
	// The newly granted administrator can use admin APIs immediately on its
	// next authenticated request; the existing session reads current user data.
	response = env.do(t, account.Client, http.MethodGet, "/api/admin/users", nil)
	requireStatus(t, response, http.StatusOK)
	response = env.do(t, admin.Client, http.MethodPatch, "/api/admin/users/"+account.User.ID, map[string]any{"admin": false})
	requireStatus(t, response, http.StatusOK)
	response = env.do(t, account.Client, http.MethodGet, "/api/admin/users", nil)
	requireStatus(t, response, http.StatusForbidden)

	missing := env.do(t, admin.Client, http.MethodPatch, "/api/admin/users/not-a-uuid", map[string]any{"status": "active"})
	requireStatus(t, missing, http.StatusNotFound)
}

func TestFirstInitializationSeedOnlyOnce(t *testing.T) {
	dir := t.TempDir()
	cfg := Config{
		DBPath: filepath.Join(dir, "seed.db"), ProjectRoot: filepath.Join(dir, "projects"),
		AdminEmail: "admin@padstack.co.uk", SeedDomains: []string{"padstack.co.uk", "thebellchambers.co.uk"},
		MailMode: "file", MailDir: filepath.Join(dir, "mail"), SessionTTL: time.Hour, OTPTTL: time.Minute,
	}
	cfg.passwordParams = argon2Params{Memory: 1024, Iterations: 1, Parallelism: 1, SaltLength: 16, KeyLength: 32}
	if _, err := New(context.Background(), cfg); err == nil {
		t.Fatal("first initialization accepted an empty admin password")
	}
	cfg.AdminPassword = testAdminPassword
	cfg.SeedEmails = []string{"seed@example.org"}
	first, err := New(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	cfg.AdminEmail = "different@padstack.co.uk"
	cfg.AdminPassword = ""
	cfg.SeedEmails = []string{"different@example.org"}
	cfg.SeedDomains = []string{"different.example"}
	second, err := New(context.Background(), cfg)
	if err != nil {
		t.Fatalf("existing database required bootstrap settings again: %v", err)
	}
	defer second.Close()
	var count int
	if err := second.db.QueryRow("SELECT COUNT(*) FROM users WHERE email = ?", "different@padstack.co.uk").Scan(&count); err != nil || count != 0 {
		t.Fatal("restart seeded a second administrator")
	}
	if err := second.db.QueryRow("SELECT COUNT(*) FROM allowed_domains WHERE domain = 'different.example'").Scan(&count); err != nil || count != 0 {
		t.Fatal("restart applied seed domains again")
	}
}

func TestLoadConfigSecureDefaults(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PADSTACK_DB", filepath.Join(dir, "db.sqlite"))
	t.Setenv("PADSTACK_PROJECT_ROOT", filepath.Join(dir, "projects"))
	t.Setenv("PADSTACK_ADMIN_PASSWORD", testAdminPassword)
	t.Setenv("PADSTACK_MAIL_MODE", "file")
	t.Setenv("PADSTACK_MAIL_DIR", filepath.Join(dir, "mail"))
	t.Setenv("PADSTACK_COOKIE_SECURE", "")
	t.Setenv("PADSTACK_SESSION_TTL", "")
	t.Setenv("PADSTACK_OTP_TTL", "")
	t.Setenv("PADSTACK_ORIGINS", "")
	t.Setenv("PADSTACK_TRUST_PROXY", "")
	t.Setenv("PADSTACK_ADMIN_EMAIL", "")
	t.Setenv("PADSTACK_SEED_DOMAINS", "")
	t.Setenv("PADSTACK_SEED_EMAILS", "")
	t.Setenv("PADSTACK_OTP_SECRET", "")
	cfg, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.CookieSecure || cfg.AdminEmail != "admin@padstack.co.uk" || cfg.SessionTTL != defaultSessionTTL {
		t.Fatalf("unsafe or incorrect defaults: %+v", cfg)
	}
	if len(cfg.SeedDomains) != 2 || cfg.SeedDomains[0] != "padstack.co.uk" || cfg.SeedDomains[1] != "thebellchambers.co.uk" {
		t.Fatalf("wrong seed domains: %+v", cfg.SeedDomains)
	}
}
