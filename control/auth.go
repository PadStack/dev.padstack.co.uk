package control

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"net/http"
	"regexp"
	"time"
)

const (
	registrationMessage = "If registration is allowed, verification instructions will be sent."
	resendMessage       = "If verification is required, instructions will be sent."
	forgotMessage       = "If a password reset is available, instructions will be sent."
	otpResendInterval   = 60 * time.Second
	otpMaxPerHour       = 5
	otpMaxAttempts      = 5
)

var otpPattern = regexp.MustCompile(`^[0-9]{6}$`)

func (a *App) handleRegister(w http.ResponseWriter, r *http.Request) {
	var request struct {
		Email    string `json:"email"`
		Password string `json:"password"`
	}
	if !decodeJSON(w, r, &request) {
		return
	}
	email, emailErr := normalizeEmail(request.Email)
	if emailErr != nil || validatePassword(request.Password) != nil {
		writeError(w, http.StatusBadRequest, "invalid registration request")
		return
	}
	allowed, err := a.registrationAllowed(r.Context(), email)
	if err != nil {
		a.internalError(w, "check registration allowlist", err)
		return
	}
	if !allowed {
		writeJSON(w, http.StatusAccepted, map[string]string{"message": registrationMessage})
		return
	}
	passwordHash, err := a.hashPassword(request.Password)
	if err != nil {
		a.internalError(w, "hash registration password", err)
		return
	}
	userID, err := a.newID()
	if err != nil {
		a.internalError(w, "allocate user ID", err)
		return
	}
	now := a.now().Unix()
	result, err := a.db.ExecContext(r.Context(), `INSERT OR IGNORE INTO users
		(id, email, password_hash, status, is_admin, created_at, updated_at)
		VALUES (?, ?, ?, 'pending', 0, ?, ?)`, userID, email, passwordHash, now, now)
	if err != nil {
		a.internalError(w, "register user", err)
		return
	}
	inserted, err := result.RowsAffected()
	if err != nil {
		a.internalError(w, "register user", err)
		return
	}
	if inserted == 1 {
		if err := a.issueOTP(r.Context(), userID, email, "verify"); err != nil {
			// A mail failure never changes the generic registration response.
			log.Printf("verification mail delivery failed: %v", err)
		}
	}
	writeJSON(w, http.StatusAccepted, map[string]string{"message": registrationMessage})
}

func (a *App) handleResend(w http.ResponseWriter, r *http.Request) {
	var request struct {
		Email string `json:"email"`
	}
	if !decodeJSON(w, r, &request) {
		return
	}
	email, err := normalizeEmail(request.Email)
	if err == nil {
		var userID string
		err = a.db.QueryRowContext(r.Context(), "SELECT id FROM users WHERE email = ? AND status = 'pending'", email).Scan(&userID)
		if err == nil {
			if err := a.issueOTP(r.Context(), userID, email, "verify"); err != nil {
				log.Printf("verification resend failed: %v", err)
			}
		} else if !errors.Is(err, sql.ErrNoRows) {
			a.internalError(w, "resend verification", err)
			return
		}
	}
	writeJSON(w, http.StatusAccepted, map[string]string{"message": resendMessage})
}

func (a *App) issueOTP(ctx context.Context, userID, email, purpose string) error {
	tx, err := a.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := a.now()
	var latest int64
	err = tx.QueryRowContext(ctx, `SELECT created_at FROM otps
		WHERE user_id = ? AND purpose = ? ORDER BY created_at DESC LIMIT 1`, userID, purpose).Scan(&latest)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if err == nil && now.Sub(time.Unix(latest, 0)) < otpResendInterval {
		return nil
	}
	var sent int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM otps
		WHERE user_id = ? AND purpose = ? AND created_at > ?`, userID, purpose, now.Add(-time.Hour).Unix()).Scan(&sent); err != nil {
		return err
	}
	if sent >= otpMaxPerHour {
		return nil
	}
	code, err := randomOTP()
	if err != nil {
		return err
	}
	otpID, err := a.newID()
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE otps SET consumed_at = ?
		WHERE user_id = ? AND purpose = ? AND consumed_at IS NULL`, now.Unix(), userID, purpose); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO otps
		(id, user_id, purpose, code_hash, created_at, expires_at)
		VALUES (?, ?, ?, ?, ?, ?)`, otpID, userID, purpose, a.hashOTP(code), now.Unix(), now.Add(a.cfg.OTPTTL).Unix()); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	subject := "Your PadStack verification code"
	body := fmt.Sprintf("Your PadStack verification code is: %s\n\nThis code expires in %d minutes. If you did not request it, ignore this message.\n", code, int(a.cfg.OTPTTL.Minutes()))
	if purpose == "reset" {
		subject = "Your PadStack password reset code"
		body = fmt.Sprintf("Your PadStack password reset code is: %s\n\nThis code expires in %d minutes. If you did not request it, ignore this message.\n", code, int(a.cfg.OTPTTL.Minutes()))
	}
	if err := a.mailer.Send(ctx, email, subject, body); err != nil {
		return fmt.Errorf("deliver OTP: %w", err)
	}
	return nil
}

func (a *App) handleVerify(w http.ResponseWriter, r *http.Request) {
	var request struct {
		Email string `json:"email"`
		OTP   string `json:"otp"`
	}
	if !decodeJSON(w, r, &request) {
		return
	}
	email, emailErr := normalizeEmail(request.Email)
	if emailErr != nil || !otpPattern.MatchString(request.OTP) {
		writeError(w, http.StatusBadRequest, "verification failed")
		return
	}
	tx, err := a.db.BeginTx(r.Context(), nil)
	if err != nil {
		a.internalError(w, "verify account", err)
		return
	}
	defer tx.Rollback()
	var userID string
	err = tx.QueryRowContext(r.Context(), "SELECT id FROM users WHERE email = ? AND status = 'pending'", email).Scan(&userID)
	if err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			a.internalError(w, "verify account lookup", err)
			return
		}
		writeError(w, http.StatusBadRequest, "verification failed")
		return
	}
	otpID, valid := a.checkOTPInTransaction(r.Context(), w, tx, userID, "verify", request.OTP, "verification failed")
	if !valid {
		return
	}
	now := a.now().Unix()
	if _, err := tx.ExecContext(r.Context(), `UPDATE users SET status = 'active', verified_at = ?, updated_at = ? WHERE id = ? AND status = 'pending'`, now, now, userID); err != nil {
		a.internalError(w, "activate verified account", err)
		return
	}
	if _, err := tx.ExecContext(r.Context(), "UPDATE otps SET consumed_at = ? WHERE id = ?", now, otpID); err != nil {
		a.internalError(w, "consume verification OTP", err)
		return
	}
	if err := tx.Commit(); err != nil {
		a.internalError(w, "commit verification", err)
		return
	}
	if err := a.createSession(r.Context(), w, userID); err != nil {
		a.internalError(w, "create verification session", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"message": "verified"})
}

// checkOTPInTransaction returns an empty ID and false after writing the generic
// failure response when an OTP cannot be used. Failed comparisons are committed
// so attempt limits cannot be bypassed by racing requests.
func (a *App) checkOTPInTransaction(ctx context.Context, w http.ResponseWriter, tx *sql.Tx, userID, purpose, code, failureMessage string) (string, bool) {
	var otpID string
	var storedHash []byte
	var expiresAt int64
	var attempts int
	err := tx.QueryRowContext(ctx, `SELECT id, code_hash, expires_at, attempts FROM otps
		WHERE user_id = ? AND purpose = ? AND consumed_at IS NULL
		ORDER BY created_at DESC LIMIT 1`, userID, purpose).Scan(&otpID, &storedHash, &expiresAt, &attempts)
	now := a.now().Unix()
	if errors.Is(err, sql.ErrNoRows) || (err == nil && (expiresAt <= now || attempts >= otpMaxAttempts)) {
		writeError(w, http.StatusBadRequest, failureMessage)
		return "", false
	}
	if err != nil {
		a.internalError(w, "OTP lookup", err)
		return "", false
	}
	if !equalHash(storedHash, a.hashOTP(code)) {
		attempts++
		if attempts >= otpMaxAttempts {
			_, err = tx.ExecContext(ctx, "UPDATE otps SET attempts = ?, consumed_at = ? WHERE id = ?", attempts, now, otpID)
		} else {
			_, err = tx.ExecContext(ctx, "UPDATE otps SET attempts = ? WHERE id = ?", attempts, otpID)
		}
		if err != nil {
			a.internalError(w, "record OTP attempt", err)
			return "", false
		}
		if err := tx.Commit(); err != nil {
			a.internalError(w, "commit OTP attempt", err)
			return "", false
		}
		writeError(w, http.StatusBadRequest, failureMessage)
		return "", false
	}
	return otpID, true
}

func (a *App) handleLogin(w http.ResponseWriter, r *http.Request) {
	var request struct {
		Email    string `json:"email"`
		Password string `json:"password"`
	}
	if !decodeJSON(w, r, &request) {
		return
	}
	email, emailErr := normalizeEmail(request.Email)
	var userID, encodedHash, status string
	var err error
	if emailErr == nil {
		err = a.db.QueryRowContext(r.Context(), "SELECT id, password_hash, status FROM users WHERE email = ?", email).Scan(&userID, &encodedHash, &status)
	}
	if emailErr != nil || errors.Is(err, sql.ErrNoRows) {
		_, _ = verifyPassword(a.dummyHash, request.Password)
		writeError(w, http.StatusUnauthorized, "invalid credentials")
		return
	}
	if err != nil {
		a.internalError(w, "login lookup", err)
		return
	}
	matches, hashErr := verifyPassword(encodedHash, request.Password)
	if hashErr != nil || !matches || status != "active" {
		writeError(w, http.StatusUnauthorized, "invalid credentials")
		return
	}
	if cookie, err := r.Cookie(a.sessionCookieName()); err == nil {
		_, _ = a.db.ExecContext(r.Context(), "DELETE FROM sessions WHERE token_hash = ?", hashToken(cookie.Value))
	}
	if err := a.createSession(r.Context(), w, userID); err != nil {
		a.internalError(w, "create login session", err)
		return
	}
	user, err := a.userByID(r.Context(), userID)
	if err != nil {
		a.internalError(w, "load login user", err)
		return
	}
	writeJSON(w, http.StatusOK, user)
}

func (a *App) handleLogout(w http.ResponseWriter, r *http.Request) {
	if cookie, err := r.Cookie(a.sessionCookieName()); err == nil {
		if _, err := a.db.ExecContext(r.Context(), "DELETE FROM sessions WHERE token_hash = ?", hashToken(cookie.Value)); err != nil {
			a.internalError(w, "logout", err)
			return
		}
	}
	a.clearSessionCookie(w)
	w.WriteHeader(http.StatusNoContent)
}

func (a *App) handleMe(w http.ResponseWriter, r *http.Request, user User) {
	var selected sql.NullString
	if err := a.db.QueryRowContext(r.Context(), "SELECT project_id FROM user_selections WHERE user_id = ?", user.ID).Scan(&selected); err != nil && !errors.Is(err, sql.ErrNoRows) {
		a.internalError(w, "load selected project", err)
		return
	}
	response := struct {
		User
		SelectedProjectID *string `json:"selected_project_id"`
	}{User: user}
	if selected.Valid {
		response.SelectedProjectID = &selected.String
	}
	writeJSON(w, http.StatusOK, response)
}

func (a *App) handleForgot(w http.ResponseWriter, r *http.Request) {
	var request struct {
		Email string `json:"email"`
	}
	if !decodeJSON(w, r, &request) {
		return
	}
	email, err := normalizeEmail(request.Email)
	if err == nil {
		var userID string
		err = a.db.QueryRowContext(r.Context(), "SELECT id FROM users WHERE email = ? AND status = 'active'", email).Scan(&userID)
		if err == nil {
			if err := a.issueOTP(r.Context(), userID, email, "reset"); err != nil {
				log.Printf("password reset mail delivery failed: %v", err)
			}
		} else if !errors.Is(err, sql.ErrNoRows) {
			a.internalError(w, "forgot password", err)
			return
		}
	}
	writeJSON(w, http.StatusAccepted, map[string]string{"message": forgotMessage})
}

func (a *App) handleReset(w http.ResponseWriter, r *http.Request) {
	var request struct {
		Email       string `json:"email"`
		OTP         string `json:"otp"`
		NewPassword string `json:"new_password"`
	}
	if !decodeJSON(w, r, &request) {
		return
	}
	email, emailErr := normalizeEmail(request.Email)
	if emailErr != nil || !otpPattern.MatchString(request.OTP) || validatePassword(request.NewPassword) != nil {
		writeError(w, http.StatusBadRequest, "password reset failed")
		return
	}
	tx, err := a.db.BeginTx(r.Context(), nil)
	if err != nil {
		a.internalError(w, "reset password", err)
		return
	}
	defer tx.Rollback()
	var userID string
	if err := tx.QueryRowContext(r.Context(), "SELECT id FROM users WHERE email = ? AND status = 'active'", email).Scan(&userID); err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			a.internalError(w, "reset user lookup", err)
			return
		}
		writeError(w, http.StatusBadRequest, "password reset failed")
		return
	}
	_, valid := a.checkOTPInTransaction(r.Context(), w, tx, userID, "reset", request.OTP, "password reset failed")
	if !valid {
		return
	}
	passwordHash, err := a.hashPassword(request.NewPassword)
	if err != nil {
		a.internalError(w, "hash reset password", err)
		return
	}
	now := a.now().Unix()
	if _, err := tx.ExecContext(r.Context(), "UPDATE users SET password_hash = ?, updated_at = ? WHERE id = ?", passwordHash, now, userID); err != nil {
		a.internalError(w, "update reset password", err)
		return
	}
	if _, err := tx.ExecContext(r.Context(), "UPDATE otps SET consumed_at = ? WHERE user_id = ? AND purpose = 'reset' AND consumed_at IS NULL", now, userID); err != nil {
		a.internalError(w, "consume reset OTP", err)
		return
	}
	if _, err := tx.ExecContext(r.Context(), "DELETE FROM sessions WHERE user_id = ?", userID); err != nil {
		a.internalError(w, "revoke reset sessions", err)
		return
	}
	if err := tx.Commit(); err != nil {
		a.internalError(w, "commit password reset", err)
		return
	}
	a.clearSessionCookie(w)
	writeJSON(w, http.StatusOK, map[string]string{"message": "password reset"})
}

func (a *App) userByID(ctx context.Context, id string) (User, error) {
	return scanUser(a.db.QueryRowContext(ctx, "SELECT "+userColumns+" FROM users WHERE id = ?", id))
}
