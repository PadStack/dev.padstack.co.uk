package control

import (
	"database/sql"
	"errors"
	"net/http"
	"strings"
)

type domainEntry struct {
	Domain string `json:"domain"`
}

type emailEntry struct {
	Email string `json:"email"`
}

func (a *App) handleAdminDomains(w http.ResponseWriter, r *http.Request, _ User) {
	if r.Method == http.MethodGet {
		rows, err := a.db.QueryContext(r.Context(), "SELECT domain FROM allowed_domains ORDER BY domain")
		if err != nil {
			a.internalError(w, "list allowed domains", err)
			return
		}
		defer rows.Close()
		domains := make([]string, 0)
		for rows.Next() {
			var domain string
			if err := rows.Scan(&domain); err != nil {
				a.internalError(w, "scan allowed domains", err)
				return
			}
			domains = append(domains, domain)
		}
		if err := rows.Err(); err != nil {
			a.internalError(w, "list allowed domains", err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"domains": domains})
		return
	}
	var request domainEntry
	if !decodeJSON(w, r, &request) {
		return
	}
	domain := strings.ToLower(strings.TrimSpace(request.Domain))
	if !validDomain(domain) {
		writeError(w, http.StatusBadRequest, "invalid domain")
		return
	}
	result, err := a.db.ExecContext(r.Context(), "INSERT OR IGNORE INTO allowed_domains(domain, created_at) VALUES (?, ?)", domain, a.now().Unix())
	if err != nil {
		a.internalError(w, "add allowed domain", err)
		return
	}
	inserted, _ := result.RowsAffected()
	status := http.StatusOK
	if inserted == 1 {
		status = http.StatusCreated
	}
	writeJSON(w, status, domainEntry{Domain: domain})
}

func (a *App) handleAdminDomainDelete(w http.ResponseWriter, r *http.Request, _ User) {
	domain := strings.ToLower(r.PathValue("domain"))
	if !validDomain(domain) {
		writeError(w, http.StatusBadRequest, "invalid domain")
		return
	}
	if _, err := a.db.ExecContext(r.Context(), "DELETE FROM allowed_domains WHERE domain = ?", domain); err != nil {
		a.internalError(w, "remove allowed domain", err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (a *App) handleAdminEmails(w http.ResponseWriter, r *http.Request, _ User) {
	if r.Method == http.MethodGet {
		rows, err := a.db.QueryContext(r.Context(), "SELECT email FROM allowed_emails ORDER BY email")
		if err != nil {
			a.internalError(w, "list allowed emails", err)
			return
		}
		defer rows.Close()
		emails := make([]string, 0)
		for rows.Next() {
			var email string
			if err := rows.Scan(&email); err != nil {
				a.internalError(w, "scan allowed emails", err)
				return
			}
			emails = append(emails, email)
		}
		if err := rows.Err(); err != nil {
			a.internalError(w, "list allowed emails", err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"emails": emails})
		return
	}
	var request emailEntry
	if !decodeJSON(w, r, &request) {
		return
	}
	email, err := normalizeEmail(request.Email)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid email")
		return
	}
	result, err := a.db.ExecContext(r.Context(), "INSERT OR IGNORE INTO allowed_emails(email, created_at) VALUES (?, ?)", email, a.now().Unix())
	if err != nil {
		a.internalError(w, "add allowed email", err)
		return
	}
	inserted, _ := result.RowsAffected()
	status := http.StatusOK
	if inserted == 1 {
		status = http.StatusCreated
	}
	writeJSON(w, status, emailEntry{Email: email})
}

func (a *App) handleAdminEmailDelete(w http.ResponseWriter, r *http.Request, _ User) {
	email, err := normalizeEmail(r.PathValue("email"))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid email")
		return
	}
	if _, err := a.db.ExecContext(r.Context(), "DELETE FROM allowed_emails WHERE email = ?", email); err != nil {
		a.internalError(w, "remove allowed email", err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (a *App) handleAdminUsers(w http.ResponseWriter, r *http.Request, _ User) {
	rows, err := a.db.QueryContext(r.Context(), "SELECT "+userColumns+" FROM users ORDER BY created_at, email")
	if err != nil {
		a.internalError(w, "list users", err)
		return
	}
	defer rows.Close()
	users := make([]User, 0)
	for rows.Next() {
		user, err := scanUser(rows)
		if err != nil {
			a.internalError(w, "scan users", err)
			return
		}
		users = append(users, user)
	}
	if err := rows.Err(); err != nil {
		a.internalError(w, "list users", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"users": users})
}

func (a *App) handleAdminUserPatch(w http.ResponseWriter, r *http.Request, _ User) {
	userID := r.PathValue("id")
	if !validUUID(userID) {
		writeError(w, http.StatusNotFound, "user not found")
		return
	}
	var request struct {
		Status *string `json:"status"`
		Admin  *bool   `json:"admin"`
	}
	if !decodeJSON(w, r, &request) {
		return
	}
	if request.Status == nil && request.Admin == nil {
		writeError(w, http.StatusBadRequest, "status or admin is required")
		return
	}
	if request.Status != nil && *request.Status != "active" && *request.Status != "suspended" {
		writeError(w, http.StatusBadRequest, "status must be active or suspended")
		return
	}
	tx, err := a.db.BeginTx(r.Context(), nil)
	if err != nil {
		a.internalError(w, "update user", err)
		return
	}
	defer tx.Rollback()
	var currentStatus string
	var currentAdmin int
	if err := tx.QueryRowContext(r.Context(), "SELECT status, is_admin FROM users WHERE id = ?", userID).Scan(&currentStatus, &currentAdmin); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusNotFound, "user not found")
		} else {
			a.internalError(w, "load user for update", err)
		}
		return
	}
	newStatus := currentStatus
	if request.Status != nil {
		newStatus = *request.Status
	}
	newAdmin := currentAdmin == 1
	if request.Admin != nil {
		newAdmin = *request.Admin
	}
	if newAdmin && newStatus != "active" {
		writeError(w, http.StatusConflict, "an administrator must be active")
		return
	}
	if currentStatus == "active" && currentAdmin == 1 && (newStatus != "active" || !newAdmin) {
		var otherAdmins int
		if err := tx.QueryRowContext(r.Context(), "SELECT COUNT(*) FROM users WHERE id <> ? AND status = 'active' AND is_admin = 1", userID).Scan(&otherAdmins); err != nil {
			a.internalError(w, "check remaining administrators", err)
			return
		}
		if otherAdmins == 0 {
			writeError(w, http.StatusConflict, "cannot remove the last active administrator")
			return
		}
	}
	if newStatus == "suspended" && currentStatus != "suspended" {
		if err := a.stopPi(r.Context(), userID); err != nil {
			a.internalError(w, "stop suspended user worker", err)
			return
		}
	}
	now := a.now().Unix()
	verifiedAt := any(nil)
	if newStatus == "active" {
		verifiedAt = now
	}
	if _, err := tx.ExecContext(r.Context(), `UPDATE users SET status = ?, is_admin = ?,
		verified_at = CASE WHEN ? = 'active' THEN COALESCE(verified_at, ?) ELSE verified_at END,
		updated_at = ? WHERE id = ?`, newStatus, boolInt(newAdmin), newStatus, verifiedAt, now, userID); err != nil {
		a.internalError(w, "update user", err)
		return
	}
	if newStatus == "suspended" {
		if _, err := tx.ExecContext(r.Context(), "DELETE FROM sessions WHERE user_id = ?", userID); err != nil {
			a.internalError(w, "revoke suspended user sessions", err)
			return
		}
		if _, err := tx.ExecContext(r.Context(), "DELETE FROM user_selections WHERE user_id = ?", userID); err != nil {
			a.internalError(w, "clear suspended user selection", err)
			return
		}
	}
	if err := tx.Commit(); err != nil {
		a.internalError(w, "commit user update", err)
		return
	}
	user, err := a.userByID(r.Context(), userID)
	if err != nil {
		a.internalError(w, "load updated user", err)
		return
	}
	writeJSON(w, http.StatusOK, user)
}

func boolInt(value bool) int {
	if value {
		return 1
	}
	return 0
}
