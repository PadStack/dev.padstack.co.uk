package control

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"log"
	"mime"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const jsonHeader = "X-PadStack-JSON"

type contextKey int

const userContextKey contextKey = 1

// User is the safe public representation of a control-plane user.
type User struct {
	ID         string     `json:"id"`
	Email      string     `json:"email"`
	Status     string     `json:"status"`
	Admin      bool       `json:"admin"`
	VerifiedAt *time.Time `json:"verified_at,omitempty"`
	CreatedAt  time.Time  `json:"created_at"`
}

func (a *App) recovery(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if recovered := recover(); recovered != nil {
				log.Printf("recovered HTTP panic method=%s", r.Method)
				writeError(w, http.StatusInternalServerError, "internal error")
			}
		}()
		next.ServeHTTP(w, r)
	})
}

func (a *App) securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		if strings.HasPrefix(r.URL.Path, "/api/") {
			w.Header().Set("Cache-Control", "no-store")
		}
		next.ServeHTTP(w, r)
	})
}

func (a *App) csrf(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
			if r.Header.Get(jsonHeader) != "1" {
				writeError(w, http.StatusForbidden, "custom JSON header required")
				return
			}
			mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
			if err != nil || mediaType != "application/json" {
				writeError(w, http.StatusUnsupportedMediaType, "application/json required")
				return
			}
			if origin := r.Header.Get("Origin"); origin != "" && !a.originAllowed(r, origin) {
				writeError(w, http.StatusForbidden, "origin not allowed")
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

func (a *App) originAllowed(r *http.Request, origin string) bool {
	candidate, err := canonicalOrigin(origin)
	if err != nil {
		return false
	}
	if len(a.cfg.Origins) > 0 {
		for _, allowed := range a.cfg.Origins {
			canonical, err := canonicalOrigin(allowed)
			if err == nil && candidate == canonical {
				return true
			}
		}
		return false
	}
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	host := r.Host
	if a.cfg.TrustProxy {
		if forwarded := strings.TrimSpace(strings.Split(r.Header.Get("X-Forwarded-Proto"), ",")[0]); forwarded == "http" || forwarded == "https" {
			scheme = forwarded
		}
		if forwarded := strings.TrimSpace(strings.Split(r.Header.Get("X-Forwarded-Host"), ",")[0]); forwarded != "" {
			host = forwarded
		}
	}
	expected, err := canonicalOrigin((&url.URL{Scheme: scheme, Host: host}).String())
	return err == nil && candidate == expected
}

func decodeJSON(w http.ResponseWriter, r *http.Request, destination any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(destination); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON request")
		return false
	}
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		writeError(w, http.StatusBadRequest, "invalid JSON request")
		return false
	}
	return true
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func writeError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]string{"error": message})
}

func (a *App) sessionCookieName() string {
	if a.cfg.CookieSecure {
		return "__Host-padstack_session"
	}
	return "padstack_session"
}

func (a *App) setSessionCookie(w http.ResponseWriter, token string, expires time.Time) {
	http.SetCookie(w, &http.Cookie{
		Name: a.sessionCookieName(), Value: token, Path: "/",
		Expires: expires.UTC(), MaxAge: int(a.cfg.SessionTTL.Seconds()),
		HttpOnly: true, Secure: a.cfg.CookieSecure, SameSite: http.SameSiteLaxMode,
	})
}

func (a *App) clearSessionCookie(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{
		Name: a.sessionCookieName(), Value: "", Path: "/",
		Expires: time.Unix(1, 0), MaxAge: -1,
		HttpOnly: true, Secure: a.cfg.CookieSecure, SameSite: http.SameSiteLaxMode,
	})
}

func (a *App) createSession(ctx context.Context, w http.ResponseWriter, userID string) error {
	token, err := randomToken(32)
	if err != nil {
		return err
	}
	now := a.now()
	expires := now.Add(a.cfg.SessionTTL)
	if _, err := a.db.ExecContext(ctx, "INSERT INTO sessions(token_hash, user_id, created_at, expires_at) VALUES (?, ?, ?, ?)",
		hashToken(token), userID, now.Unix(), expires.Unix()); err != nil {
		return err
	}
	a.setSessionCookie(w, token, expires)
	return nil
}

func (a *App) authenticate(w http.ResponseWriter, r *http.Request) (User, bool) {
	cookie, err := r.Cookie(a.sessionCookieName())
	if err != nil || len(cookie.Value) < 40 || len(cookie.Value) > 128 {
		writeError(w, http.StatusUnauthorized, "authentication required")
		return User{}, false
	}
	var user User
	var createdAt int64
	var verified sql.NullInt64
	var admin int
	var expiresAt int64
	err = a.db.QueryRowContext(r.Context(), `SELECT u.id, u.email, u.status, u.is_admin,
		u.verified_at, u.created_at, s.expires_at
		FROM sessions s JOIN users u ON u.id = s.user_id
		WHERE s.token_hash = ?`, hashToken(cookie.Value)).Scan(
		&user.ID, &user.Email, &user.Status, &admin, &verified, &createdAt, &expiresAt)
	if errors.Is(err, sql.ErrNoRows) {
		writeError(w, http.StatusUnauthorized, "authentication required")
		return User{}, false
	}
	if err != nil {
		a.internalError(w, "authenticate", err)
		return User{}, false
	}
	if expiresAt <= a.now().Unix() || user.Status != "active" {
		_, _ = a.db.ExecContext(r.Context(), "DELETE FROM sessions WHERE token_hash = ?", hashToken(cookie.Value))
		a.clearSessionCookie(w)
		writeError(w, http.StatusUnauthorized, "authentication required")
		return User{}, false
	}
	user.Admin = admin == 1
	user.CreatedAt = time.Unix(createdAt, 0).UTC()
	if verified.Valid {
		value := time.Unix(verified.Int64, 0).UTC()
		user.VerifiedAt = &value
	}
	return user, true
}

func scanUser(scanner interface{ Scan(...any) error }) (User, error) {
	var user User
	var admin int
	var verified sql.NullInt64
	var created int64
	if err := scanner.Scan(&user.ID, &user.Email, &user.Status, &admin, &verified, &created); err != nil {
		return User{}, err
	}
	user.Admin = admin == 1
	user.CreatedAt = time.Unix(created, 0).UTC()
	if verified.Valid {
		value := time.Unix(verified.Int64, 0).UTC()
		user.VerifiedAt = &value
	}
	return user, nil
}

const userColumns = "id, email, status, is_admin, verified_at, created_at"
