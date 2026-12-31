package control

import (
	"bytes"
	"database/sql"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestRegistrationAllowlistExactAndGeneric(t *testing.T) {
	env := newTestEnv(t)
	allowed := []string{
		"first@padstack.co.uk",
		"second@thebellchambers.co.uk",
		"individual@example.net",
		"CaseSensitiveLocal@PADSTACK.CO.UK",
	}
	var genericBody string
	for index, email := range allowed {
		client := env.client(t)
		response := env.register(t, client, email)
		requireStatus(t, response, http.StatusAccepted)
		if index == 0 {
			genericBody = string(response.Body)
		}
		if string(response.Body) != genericBody {
			t.Fatalf("registration response differs for %s", email)
		}
		var count int
		if err := env.app.db.QueryRow("SELECT COUNT(*) FROM users WHERE email = ? COLLATE NOCASE", email).Scan(&count); err != nil || count != 1 {
			t.Fatalf("allowed user %s was not created: count=%d err=%v", email, count, err)
		}
	}
	denied := []string{
		"other@example.net",
		"attacker@sub.padstack.co.uk",
		"attacker@evilpadstack.co.uk",
		"attacker@padstack.co.uk.example.com",
		"attacker@thebellchambers.co.uk.evil",
	}
	for _, email := range denied {
		before := env.mailCount(t)
		response := env.register(t, env.client(t), email)
		requireStatus(t, response, http.StatusAccepted)
		if string(response.Body) != genericBody {
			t.Fatalf("denied registration leaked allowlist status for %s", email)
		}
		if env.mailCount(t) != before {
			t.Fatalf("denied registration sent mail for %s", email)
		}
		var count int
		if err := env.app.db.QueryRow("SELECT COUNT(*) FROM users WHERE email = ?", email).Scan(&count); err != nil || count != 0 {
			t.Fatalf("denied user %s was created", email)
		}
	}

	before := env.mailCount(t)
	duplicate := env.register(t, env.client(t), "first@padstack.co.uk")
	requireStatus(t, duplicate, http.StatusAccepted)
	if string(duplicate.Body) != genericBody || env.mailCount(t) != before {
		t.Fatal("duplicate registration was not generic or sent another OTP")
	}
	weak := env.do(t, env.client(t), http.MethodPost, "/api/auth/register", map[string]any{"email": "weak@padstack.co.uk", "password": "short"})
	requireStatus(t, weak, http.StatusBadRequest)
}

func TestOTPVerificationHashingSingleUseAndAttempts(t *testing.T) {
	env := newTestEnv(t)
	client := env.client(t)
	requireStatus(t, env.register(t, client, "otp@padstack.co.uk"), http.StatusAccepted)
	code := env.latestCode(t, "otp@padstack.co.uk", "verification code")
	var stored []byte
	if err := env.app.db.QueryRow("SELECT code_hash FROM otps").Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if len(stored) != 32 || bytes.Contains(stored, []byte(code)) {
		t.Fatal("OTP was not stored as a fixed-size keyed hash")
	}
	wrong := "000000"
	if code == wrong {
		wrong = "000001"
	}
	response := env.do(t, client, http.MethodPost, "/api/auth/verify", map[string]any{"email": "otp@padstack.co.uk", "otp": wrong})
	requireStatus(t, response, http.StatusBadRequest)
	response = env.do(t, client, http.MethodPost, "/api/auth/verify", map[string]any{"email": "otp@padstack.co.uk", "otp": code})
	requireStatus(t, response, http.StatusOK)
	response = env.do(t, client, http.MethodGet, "/api/auth/me", nil)
	requireStatus(t, response, http.StatusOK)
	if user := decodeResponse[User](t, response); user.Status != "active" || user.VerifiedAt == nil {
		t.Fatalf("verification did not activate user: %+v", user)
	}
	var consumed sql.NullInt64
	if err := env.app.db.QueryRow("SELECT consumed_at FROM otps").Scan(&consumed); err != nil || !consumed.Valid {
		t.Fatalf("OTP was not consumed: %v", err)
	}
	response = env.do(t, env.client(t), http.MethodPost, "/api/auth/verify", map[string]any{"email": "otp@padstack.co.uk", "otp": code})
	requireStatus(t, response, http.StatusBadRequest)

	// A separate pending account demonstrates that five failed comparisons burn
	// an otherwise valid code.
	requireStatus(t, env.register(t, env.client(t), "attempts@padstack.co.uk"), http.StatusAccepted)
	attemptCode := env.latestCode(t, "attempts@padstack.co.uk", "verification code")
	for attempt := 0; attempt < otpMaxAttempts; attempt++ {
		wrong = "111111"
		if wrong == attemptCode {
			wrong = "111112"
		}
		response = env.do(t, env.client(t), http.MethodPost, "/api/auth/verify", map[string]any{"email": "attempts@padstack.co.uk", "otp": wrong})
		requireStatus(t, response, http.StatusBadRequest)
	}
	response = env.do(t, env.client(t), http.MethodPost, "/api/auth/verify", map[string]any{"email": "attempts@padstack.co.uk", "otp": attemptCode})
	requireStatus(t, response, http.StatusBadRequest)
}

func TestOTPExpiryResendAndRateLimit(t *testing.T) {
	t.Run("expiry", func(t *testing.T) {
		env := newTestEnv(t)
		requireStatus(t, env.register(t, env.client(t), "expired@padstack.co.uk"), http.StatusAccepted)
		code := env.latestCode(t, "expired@padstack.co.uk", "verification code")
		if _, err := env.app.db.Exec("UPDATE otps SET expires_at = ?", time.Now().Add(-time.Second).Unix()); err != nil {
			t.Fatal(err)
		}
		response := env.do(t, env.client(t), http.MethodPost, "/api/auth/verify", map[string]any{"email": "expired@padstack.co.uk", "otp": code})
		requireStatus(t, response, http.StatusBadRequest)
	})

	t.Run("resend invalidates old code and is rate limited", func(t *testing.T) {
		env := newTestEnv(t)
		client := env.client(t)
		requireStatus(t, env.register(t, client, "resend@padstack.co.uk"), http.StatusAccepted)
		oldCode := env.latestCode(t, "resend@padstack.co.uk", "verification code")
		before := env.mailCount(t)
		response := env.do(t, client, http.MethodPost, "/api/auth/resend", map[string]any{"email": "resend@padstack.co.uk"})
		requireStatus(t, response, http.StatusAccepted)
		if env.mailCount(t) != before {
			t.Fatal("immediate resend bypassed the send interval")
		}
		if _, err := env.app.db.Exec("UPDATE otps SET created_at = created_at - 120"); err != nil {
			t.Fatal(err)
		}
		response = env.do(t, client, http.MethodPost, "/api/auth/resend", map[string]any{"email": "resend@padstack.co.uk"})
		requireStatus(t, response, http.StatusAccepted)
		if env.mailCount(t) != before+1 {
			t.Fatal("resend did not issue one new code")
		}
		newCode := env.latestCode(t, "resend@padstack.co.uk", "verification code")
		if newCode == oldCode {
			// Random collisions are valid, so distinguish records by creation time.
			t.Log("new OTP coincidentally equals old OTP; checking old record consumption instead")
		}
		var activeCodes int
		if err := env.app.db.QueryRow("SELECT COUNT(*) FROM otps WHERE consumed_at IS NULL").Scan(&activeCodes); err != nil || activeCodes != 1 {
			t.Fatalf("resend left %d active codes", activeCodes)
		}
		response = env.do(t, client, http.MethodPost, "/api/auth/verify", map[string]any{"email": "resend@padstack.co.uk", "otp": newCode})
		requireStatus(t, response, http.StatusOK)
	})
}

func TestSessionsLoginLogoutAndTampering(t *testing.T) {
	env := newTestEnv(t)
	account := env.createAccount(t, "session@padstack.co.uk")
	unauthenticated := env.do(t, env.client(t), http.MethodGet, "/api/auth/me", nil)
	requireStatus(t, unauthenticated, http.StatusUnauthorized)

	_, wrong := env.login(t, account.Email, "definitely-wrong-password")
	requireStatus(t, wrong, http.StatusUnauthorized)
	loginClient, loggedIn := env.login(t, account.Email, account.Password)
	requireStatus(t, loggedIn, http.StatusOK)
	cookies := loginClient.Jar.Cookies(mustURL(t, env.server.URL))
	if len(cookies) != 1 || cookies[0].Name != "padstack_session" {
		t.Fatalf("unexpected session cookies: %+v", cookies)
	}
	token := cookies[0].Value
	if strings.Contains(token, account.User.ID) || len(token) < 40 {
		t.Fatal("session cookie is not opaque")
	}
	var count int
	if err := env.app.db.QueryRow("SELECT COUNT(*) FROM sessions WHERE token_hash = ?", hashToken(token)).Scan(&count); err != nil || count != 1 {
		t.Fatal("opaque session token was not stored by hash")
	}
	if err := env.app.db.QueryRow("SELECT COUNT(*) FROM sessions WHERE token_hash = ?", []byte(token)).Scan(&count); err != nil || count != 0 {
		t.Fatal("raw session token was stored")
	}

	request, _ := http.NewRequest(http.MethodGet, env.server.URL+"/api/auth/me", nil)
	request.Header.Set("Cookie", "padstack_session="+token+"tampered")
	requireStatus(t, env.rawDo(t, env.client(t), request), http.StatusUnauthorized)

	if _, err := env.app.db.Exec("UPDATE sessions SET expires_at = ?", time.Now().Add(-time.Second).Unix()); err != nil {
		t.Fatal(err)
	}
	response := env.do(t, loginClient, http.MethodGet, "/api/auth/me", nil)
	requireStatus(t, response, http.StatusUnauthorized)
	if !strings.Contains(response.Header.Get("Set-Cookie"), "Max-Age=0") && !strings.Contains(response.Header.Get("Set-Cookie"), "Max-Age=-1") {
		// net/http serializes MaxAge<0 as Max-Age=0; Expires must also be past.
		if !strings.Contains(response.Header.Get("Set-Cookie"), "Expires=") {
			t.Fatalf("expired session cookie was not cleared: %s", response.Header.Get("Set-Cookie"))
		}
	}

	freshClient, responseLogin := env.login(t, account.Email, account.Password)
	requireStatus(t, responseLogin, http.StatusOK)
	response = env.do(t, freshClient, http.MethodPost, "/api/auth/logout", nil)
	requireStatus(t, response, http.StatusNoContent)
	requireStatus(t, env.do(t, freshClient, http.MethodGet, "/api/auth/me", nil), http.StatusUnauthorized)
	// Logout is idempotent for a caller without a session.
	requireStatus(t, env.do(t, freshClient, http.MethodPost, "/api/auth/logout", nil), http.StatusNoContent)
}

func TestPasswordResetRevokesSessionsAndOTP(t *testing.T) {
	env := newTestEnv(t)
	account := env.createAccount(t, "reset@padstack.co.uk")
	client, response := env.login(t, account.Email, account.Password)
	requireStatus(t, response, http.StatusOK)
	forgot := env.do(t, env.client(t), http.MethodPost, "/api/auth/forgot", map[string]any{"email": account.Email})
	requireStatus(t, forgot, http.StatusAccepted)
	denied := env.do(t, env.client(t), http.MethodPost, "/api/auth/forgot", map[string]any{"email": "missing@example.org"})
	requireStatus(t, denied, http.StatusAccepted)
	if string(denied.Body) != string(forgot.Body) {
		t.Fatal("forgot-password responses disclose account existence")
	}
	code := env.latestCode(t, account.Email, "password reset code")
	newPassword := "new-password-456"
	reset := env.do(t, env.client(t), http.MethodPost, "/api/auth/reset", map[string]any{"email": account.Email, "otp": code, "new_password": newPassword})
	requireStatus(t, reset, http.StatusOK)
	requireStatus(t, env.do(t, client, http.MethodGet, "/api/auth/me", nil), http.StatusUnauthorized)
	_, oldLogin := env.login(t, account.Email, account.Password)
	requireStatus(t, oldLogin, http.StatusUnauthorized)
	_, newLogin := env.login(t, account.Email, newPassword)
	requireStatus(t, newLogin, http.StatusOK)
	reuse := env.do(t, env.client(t), http.MethodPost, "/api/auth/reset", map[string]any{"email": account.Email, "otp": code, "new_password": "another-password-789"})
	requireStatus(t, reuse, http.StatusBadRequest)
}

func TestCSRFOriginAndCookieAttributes(t *testing.T) {
	env := newTestEnv(t)
	client := env.client(t)
	body := bytes.NewBufferString(`{"email":"admin@padstack.co.uk","password":"wrong-password"}`)
	request, _ := http.NewRequest(http.MethodPost, env.server.URL+"/api/auth/login", body)
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Origin", env.server.URL)
	requireStatus(t, env.rawDo(t, client, request), http.StatusForbidden)

	request, _ = http.NewRequest(http.MethodPost, env.server.URL+"/api/auth/login", strings.NewReader(`{}`))
	request.Header.Set("Content-Type", "text/plain")
	request.Header.Set(jsonHeader, "1")
	requireStatus(t, env.rawDo(t, client, request), http.StatusUnsupportedMediaType)

	for _, origin := range []string{"https://evil.example", "null", env.server.URL + "/path"} {
		request, _ = http.NewRequest(http.MethodPost, env.server.URL+"/api/auth/login", strings.NewReader(`{}`))
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set(jsonHeader, "1")
		request.Header.Set("Origin", origin)
		requireStatus(t, env.rawDo(t, client, request), http.StatusForbidden)
	}
	// Non-browser clients may omit Origin, but still need the custom header.
	request, _ = http.NewRequest(http.MethodPost, env.server.URL+"/api/auth/login", strings.NewReader(`{"email":"admin@padstack.co.uk","password":"`+testAdminPassword+`"}`))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set(jsonHeader, "1")
	requireStatus(t, env.rawDo(t, client, request), http.StatusOK)

	env.app.cfg.CookieSecure = true
	register := env.register(t, env.client(t), "secure@padstack.co.uk")
	requireStatus(t, register, http.StatusAccepted)
	code := env.latestCode(t, "secure@padstack.co.uk", "verification code")
	verified := env.do(t, env.client(t), http.MethodPost, "/api/auth/verify", map[string]any{"email": "secure@padstack.co.uk", "otp": code})
	requireStatus(t, verified, http.StatusOK)
	cookie := verified.Header.Get("Set-Cookie")
	for _, expected := range []string{"__Host-padstack_session=", "HttpOnly", "Secure", "SameSite=Lax", "Path=/"} {
		if !strings.Contains(cookie, expected) {
			t.Fatalf("secure cookie lacks %q: %s", expected, cookie)
		}
	}
}

func TestHealthAndPendingLogin(t *testing.T) {
	env := newTestEnv(t)
	requireStatus(t, env.do(t, env.client(t), http.MethodGet, "/healthz", nil), http.StatusOK)
	requireStatus(t, env.register(t, env.client(t), "pending@padstack.co.uk"), http.StatusAccepted)
	_, response := env.login(t, "pending@padstack.co.uk", testPassword)
	requireStatus(t, response, http.StatusUnauthorized)
	_, missing := env.login(t, "missing@padstack.co.uk", testPassword)
	requireStatus(t, missing, http.StatusUnauthorized)
	if string(response.Body) != string(missing.Body) {
		t.Fatal("login responses differ for pending and missing accounts")
	}
}

func mustURL(t *testing.T, raw string) *url.URL {
	t.Helper()
	parsed, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	return parsed
}
