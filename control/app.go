package control

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"time"
)

// App owns the database, mailer, filesystem root and HTTP handler.
type App struct {
	cfg            Config
	db             *sql.DB
	mailer         mailer
	now            func() time.Time
	uuid           func() (string, error)
	otpSecret      []byte
	dummyHash      string
	httpHandler    http.Handler
	runtimeHTTP    *http.Client
	workspaceCache *workspaceCache
}

// New initializes or opens an installation. Seed configuration is applied only
// to a new database. The caller must close the App.
func New(ctx context.Context, cfg Config) (*App, error) {
	cfg.applyDefaults()
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	if err := prepareProjectRoot(cfg.ProjectRoot); err != nil {
		return nil, err
	}
	db, err := openDatabase(ctx, cfg)
	if err != nil {
		return nil, err
	}
	a := &App{cfg: cfg, db: db, now: time.Now}
	switch cfg.MailMode {
	case "file":
		a.mailer, err = newFileMailer(cfg.MailDir)
	case "smtp":
		addressHost, _, addressErr := net.SplitHostPort(cfg.SMTPAddr)
		if addressErr != nil {
			err = fmt.Errorf("PADSTACK_SMTP_ADDR must be host:port: %w", addressErr)
			break
		}
		host := cfg.SMTPHost
		if host == "" {
			host = addressHost
		}
		if host == "" {
			err = fmt.Errorf("PADSTACK_SMTP_HOST is required when SMTP_ADDR has no host")
			break
		}
		normalizedFrom, _ := normalizeEmail(cfg.MailFrom)
		a.mailer = &smtpMailer{
			addr: cfg.SMTPAddr, host: host, username: cfg.SMTPUsername,
			password: cfg.SMTPPassword, from: normalizedFrom,
		}
	}
	if err != nil {
		db.Close()
		return nil, err
	}
	if err := a.initializeDatabase(ctx); err != nil {
		db.Close()
		return nil, fmt.Errorf("initialize database: %w", err)
	}
	a.dummyHash, err = a.hashPassword("not-a-real-user-password")
	if err != nil {
		db.Close()
		return nil, err
	}
	// Do not retain duplicate copies of bootstrap and SMTP secrets in the
	// long-lived configuration value.
	a.cfg.AdminPassword = ""
	a.cfg.SMTPPassword = ""
	a.cfg.OTPSecret = nil
	a.runtimeHTTP = &http.Client{Timeout: 300 * time.Second}
	a.workspaceCache = newWorkspaceCache()
	a.httpHandler = a.routes()
	return a, nil
}

func (a *App) Close() error {
	if a == nil || a.db == nil {
		return nil
	}
	return a.db.Close()
}

func (a *App) Handler() http.Handler {
	return a.httpHandler
}

func (a *App) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", a.handleHealth)

	mux.HandleFunc("POST /api/auth/register", a.handleRegister)
	mux.HandleFunc("POST /api/auth/verify", a.handleVerify)
	mux.HandleFunc("POST /api/auth/resend", a.handleResend)
	mux.HandleFunc("POST /api/auth/login", a.handleLogin)
	mux.HandleFunc("POST /api/auth/logout", a.handleLogout)
	mux.HandleFunc("POST /api/auth/forgot", a.handleForgot)
	mux.HandleFunc("POST /api/auth/reset", a.handleReset)
	mux.Handle("GET /api/auth/me", a.requireAuth(a.handleMe))

	mux.Handle("GET /api/admin/allow/domains", a.requireAdmin(a.handleAdminDomains))
	mux.Handle("POST /api/admin/allow/domains", a.requireAdmin(a.handleAdminDomains))
	mux.Handle("DELETE /api/admin/allow/domains/{domain}", a.requireAdmin(a.handleAdminDomainDelete))
	mux.Handle("GET /api/admin/allow/emails", a.requireAdmin(a.handleAdminEmails))
	mux.Handle("POST /api/admin/allow/emails", a.requireAdmin(a.handleAdminEmails))
	mux.Handle("DELETE /api/admin/allow/emails/{email}", a.requireAdmin(a.handleAdminEmailDelete))
	mux.Handle("GET /api/admin/users", a.requireAdmin(a.handleAdminUsers))
	mux.Handle("PATCH /api/admin/users/{id}", a.requireAdmin(a.handleAdminUserPatch))

	mux.Handle("GET /api/workspace", a.requireAuth(a.handleWorkspace))
	mux.Handle("GET /api/projects", a.requireAuth(a.handleProjectList))
	mux.Handle("POST /api/projects", a.requireAuth(a.handleProjectCreate))
	mux.Handle("GET /api/projects/{id}", a.requireAuth(a.handleProjectGet))
	mux.Handle("PATCH /api/projects/{id}", a.requireAuth(a.handleProjectPatch))
	mux.Handle("DELETE /api/projects/{id}", a.requireAuth(a.handleProjectPurge))
	mux.Handle("POST /api/projects/{id}/archive", a.requireAuth(a.handleProjectArchive))
	mux.Handle("POST /api/projects/{id}/restore", a.requireAuth(a.handleProjectRestore))
	mux.Handle("POST /api/projects/{id}/purge", a.requireAuth(a.handleProjectPurge))
	mux.Handle("POST /api/projects/{id}/select", a.requireAuth(a.handleProjectSelect))
	mux.Handle("GET /api/projects/{id}/sync", a.requireAuth(a.handleSyncStatus))
	mux.Handle("POST /api/projects/{id}/sync/resolve", a.requireAuth(a.handleSyncResolve))
	mux.Handle("GET /api/projects/{id}/members", a.requireAuth(a.handleMemberList))
	mux.Handle("POST /api/projects/{id}/members", a.requireAuth(a.handleMemberAdd))
	mux.Handle("PATCH /api/projects/{id}/members/{userID}", a.requireAuth(a.handleMemberPatch))
	mux.Handle("DELETE /api/projects/{id}/members/{userID}", a.requireAuth(a.handleMemberDelete))

	root := http.NewServeMux()
	root.Handle("/pcbjam/", a.proxyApplication("pcbjam", "/pcbjam"))
	root.Handle("/syson/", a.proxyApplication("syson", "/syson"))
	root.Handle("/pi/", a.proxyApplication("pi", "/pi"))
	root.Handle("GET /pcbjam", http.RedirectHandler("/pcbjam/", http.StatusPermanentRedirect))
	root.Handle("GET /syson", http.RedirectHandler("/syson/", http.StatusPermanentRedirect))
	root.Handle("GET /pi", http.RedirectHandler("/pi/", http.StatusPermanentRedirect))
	root.Handle("/", a.csrf(mux))
	return a.recovery(a.securityHeaders(root))
}

type authedHandler func(http.ResponseWriter, *http.Request, User)

func (a *App) requireAuth(next authedHandler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, ok := a.authenticate(w, r)
		if !ok {
			return
		}
		next(w, r, user)
	})
}

func (a *App) requireAdmin(next authedHandler) http.Handler {
	return a.requireAuth(func(w http.ResponseWriter, r *http.Request, user User) {
		if !user.Admin {
			writeError(w, http.StatusForbidden, "administrator access required")
			return
		}
		next(w, r, user)
	})
}

func (a *App) handleHealth(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	if err := a.db.PingContext(ctx); err != nil {
		writeError(w, http.StatusServiceUnavailable, "database unavailable")
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (a *App) internalError(w http.ResponseWriter, operation string, err error) {
	if errors.Is(err, context.Canceled) {
		return
	}
	log.Printf("control operation failed op=%q error=%v", operation, err)
	writeError(w, http.StatusInternalServerError, "internal error")
}
