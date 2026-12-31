package control

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

const schema = `
CREATE TABLE IF NOT EXISTS meta (
    key TEXT PRIMARY KEY,
    value TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS app_secrets (
    key TEXT PRIMARY KEY,
    value BLOB NOT NULL
);
CREATE TABLE IF NOT EXISTS users (
    id TEXT PRIMARY KEY,
    email TEXT NOT NULL UNIQUE COLLATE NOCASE,
    password_hash TEXT NOT NULL,
    status TEXT NOT NULL CHECK (status IN ('pending', 'active', 'suspended')),
    is_admin INTEGER NOT NULL DEFAULT 0 CHECK (is_admin IN (0, 1)),
    verified_at INTEGER,
    created_at INTEGER NOT NULL,
    updated_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS allowed_domains (
    domain TEXT PRIMARY KEY COLLATE NOCASE,
    created_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS allowed_emails (
    email TEXT PRIMARY KEY COLLATE NOCASE,
    created_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS otps (
    id TEXT PRIMARY KEY,
    user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    purpose TEXT NOT NULL CHECK (purpose IN ('verify', 'reset')),
    code_hash BLOB NOT NULL,
    created_at INTEGER NOT NULL,
    expires_at INTEGER NOT NULL,
    attempts INTEGER NOT NULL DEFAULT 0,
    consumed_at INTEGER
);
CREATE INDEX IF NOT EXISTS otps_user_purpose ON otps(user_id, purpose, created_at DESC);
CREATE TABLE IF NOT EXISTS sessions (
    token_hash BLOB PRIMARY KEY,
    user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    created_at INTEGER NOT NULL,
    expires_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS sessions_user ON sessions(user_id);
CREATE INDEX IF NOT EXISTS sessions_expiry ON sessions(expires_at);
CREATE TABLE IF NOT EXISTS projects (
    id TEXT PRIMARY KEY,
    owner_id TEXT NOT NULL REFERENCES users(id),
    name TEXT NOT NULL,
    description TEXT NOT NULL DEFAULT '',
    status TEXT NOT NULL CHECK (status IN ('active', 'archived')),
    created_at INTEGER NOT NULL,
    updated_at INTEGER NOT NULL,
    archived_at INTEGER,
    purge_after INTEGER
);
CREATE INDEX IF NOT EXISTS projects_owner ON projects(owner_id);
CREATE TABLE IF NOT EXISTS project_members (
    project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    role TEXT NOT NULL CHECK (role IN ('owner', 'editor')),
    created_at INTEGER NOT NULL,
    PRIMARY KEY (project_id, user_id)
);
CREATE INDEX IF NOT EXISTS project_members_user ON project_members(user_id, project_id);
CREATE TABLE IF NOT EXISTS user_selections (
    user_id TEXT PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,
    project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    selected_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS user_selections_project ON user_selections(project_id);
CREATE TABLE IF NOT EXISTS project_runtimes (
    project_id TEXT PRIMARY KEY REFERENCES projects(id) ON DELETE CASCADE,
    syson_project_id TEXT NOT NULL,
    syson_upstream TEXT NOT NULL,
    updated_at INTEGER NOT NULL
);
`

func openDatabase(ctx context.Context, cfg Config) (*sql.DB, error) {
	// A single connection makes PRAGMA foreign_keys reliable for every
	// transaction and avoids SQLite writer contention in this control plane.
	db, err := sql.Open("sqlite", cfg.DBPath)
	if err != nil {
		return nil, fmt.Errorf("open database: %w", err)
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	for _, pragma := range []string{
		"PRAGMA foreign_keys = ON",
		"PRAGMA busy_timeout = 5000",
		"PRAGMA journal_mode = WAL",
		"PRAGMA synchronous = NORMAL",
	} {
		if _, err := db.ExecContext(ctx, pragma); err != nil {
			db.Close()
			return nil, fmt.Errorf("configure database: %w", err)
		}
	}
	if _, err := db.ExecContext(ctx, schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("migrate database: %w", err)
	}
	return db, nil
}

func (a *App) initializeDatabase(ctx context.Context) error {
	tx, err := a.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var initialized int
	err = tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM meta WHERE key = 'initialized'").Scan(&initialized)
	if err != nil {
		return err
	}
	if initialized == 0 {
		if err := validatePassword(a.cfg.AdminPassword); err != nil {
			return errors.New("PADSTACK_ADMIN_PASSWORD must be at least 12 characters on first initialization")
		}
		email, _ := normalizeEmail(a.cfg.AdminEmail)
		now := a.now().Unix()
		passwordHash, err := a.hashPassword(a.cfg.AdminPassword)
		if err != nil {
			return err
		}
		adminID, err := a.newID()
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO users
			(id, email, password_hash, status, is_admin, verified_at, created_at, updated_at)
			VALUES (?, ?, ?, 'active', 1, ?, ?, ?)`, adminID, email, passwordHash, now, now, now); err != nil {
			return fmt.Errorf("bootstrap admin: %w", err)
		}
		for _, rawDomain := range a.cfg.SeedDomains {
			domain := strings.ToLower(strings.TrimSpace(rawDomain))
			if !validDomain(domain) {
				return fmt.Errorf("invalid seed domain %q", rawDomain)
			}
			if _, err := tx.ExecContext(ctx, "INSERT OR IGNORE INTO allowed_domains(domain, created_at) VALUES (?, ?)", domain, now); err != nil {
				return err
			}
		}
		for _, rawEmail := range a.cfg.SeedEmails {
			allowedEmail, err := normalizeEmail(rawEmail)
			if err != nil {
				return fmt.Errorf("invalid seed email %q", rawEmail)
			}
			if _, err := tx.ExecContext(ctx, "INSERT OR IGNORE INTO allowed_emails(email, created_at) VALUES (?, ?)", allowedEmail, now); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO meta(key, value) VALUES ('initialized', ?)", a.now().UTC().Format(time.RFC3339)); err != nil {
			return err
		}
	}

	var secretCount int
	if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM app_secrets WHERE key = 'otp'").Scan(&secretCount); err != nil {
		return err
	}
	if len(a.cfg.OTPSecret) > 0 {
		a.otpSecret = append([]byte(nil), a.cfg.OTPSecret...)
	} else if secretCount == 0 {
		a.otpSecret = make([]byte, 32)
		if _, err := rand.Read(a.otpSecret); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO app_secrets(key, value) VALUES ('otp', ?)", a.otpSecret); err != nil {
			return err
		}
	} else if err := tx.QueryRowContext(ctx, "SELECT value FROM app_secrets WHERE key = 'otp'").Scan(&a.otpSecret); err != nil {
		return err
	}
	return tx.Commit()
}

func (a *App) registrationAllowed(ctx context.Context, email string) (bool, error) {
	parts := strings.Split(email, "@")
	var count int
	if err := a.db.QueryRowContext(ctx, `SELECT
		(SELECT COUNT(*) FROM allowed_domains WHERE domain = ?) +
		(SELECT COUNT(*) FROM allowed_emails WHERE email = ?)`, parts[1], email).Scan(&count); err != nil {
		return false, err
	}
	return count > 0, nil
}
