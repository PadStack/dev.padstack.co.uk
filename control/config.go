package control

import (
	"errors"
	"fmt"
	"net/mail"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	defaultSessionTTL = 24 * time.Hour
	defaultOTPTTL     = 10 * time.Minute
	archiveRetention  = 7 * 24 * time.Hour
)

// Config contains process configuration. Seed fields are used only when a new
// database is initialized. PasswordParams is intentionally not configurable by
// environment; its zero value selects the production defaults.
type Config struct {
	DBPath      string
	ProjectRoot string
	ListenAddr  string

	AdminEmail    string
	AdminPassword string
	SeedDomains   []string
	SeedEmails    []string

	SessionTTL   time.Duration
	OTPTTL       time.Duration
	CookieSecure bool
	TrustProxy   bool
	Origins      []string

	MailMode     string
	MailDir      string
	MailFrom     string
	SMTPAddr     string
	SMTPHost     string
	SMTPUsername string
	SMTPPassword string

	IdentitySecret string
	AgentToken     string
	PIBrokerURL    string
	SysONBrokerURL string
	PCBJamUpstream string

	// OTPSecret may be supplied by a secret manager. If empty, a random secret
	// is generated and kept in the database on first initialization.
	OTPSecret []byte

	passwordParams argon2Params
}

// LoadConfig reads configuration from the environment without logging values.
func LoadConfig() (Config, error) {
	secure, err := envBool("PADSTACK_COOKIE_SECURE", true)
	if err != nil {
		return Config{}, err
	}
	trustProxy, err := envBool("PADSTACK_TRUST_PROXY", false)
	if err != nil {
		return Config{}, err
	}
	ttl, err := envDuration("PADSTACK_SESSION_TTL", defaultSessionTTL)
	if err != nil {
		return Config{}, err
	}
	otpTTL, err := envDuration("PADSTACK_OTP_TTL", defaultOTPTTL)
	if err != nil {
		return Config{}, err
	}
	cfg := Config{
		DBPath:         os.Getenv("PADSTACK_DB"),
		ProjectRoot:    os.Getenv("PADSTACK_PROJECT_ROOT"),
		ListenAddr:     envDefault("PADSTACK_LISTEN_ADDR", "127.0.0.1:8080"),
		AdminEmail:     envDefault("PADSTACK_ADMIN_EMAIL", "admin@padstack.co.uk"),
		AdminPassword:  os.Getenv("PADSTACK_ADMIN_PASSWORD"),
		SeedDomains:    splitEnv(envDefault("PADSTACK_SEED_DOMAINS", "padstack.co.uk,thebellchambers.co.uk")),
		SeedEmails:     splitEnv(os.Getenv("PADSTACK_SEED_EMAILS")),
		SessionTTL:     ttl,
		OTPTTL:         otpTTL,
		CookieSecure:   secure,
		TrustProxy:     trustProxy,
		Origins:        splitEnv(os.Getenv("PADSTACK_ORIGINS")),
		MailMode:       envDefault("PADSTACK_MAIL_MODE", "smtp"),
		MailDir:        os.Getenv("PADSTACK_MAIL_DIR"),
		MailFrom:       os.Getenv("PADSTACK_MAIL_FROM"),
		SMTPAddr:       os.Getenv("PADSTACK_SMTP_ADDR"),
		SMTPHost:       os.Getenv("PADSTACK_SMTP_HOST"),
		SMTPUsername:   os.Getenv("PADSTACK_SMTP_USERNAME"),
		SMTPPassword:   os.Getenv("PADSTACK_SMTP_PASSWORD"),
		IdentitySecret: os.Getenv("PADSTACK_IDENTITY_SECRET"),
		AgentToken:     os.Getenv("PADSTACK_AGENT_TOKEN"),
		PIBrokerURL:    envDefault("PADSTACK_PI_BROKER_URL", "http://192.168.4.203:8193"),
		SysONBrokerURL: envDefault("PADSTACK_SYSON_BROKER_URL", "http://192.168.4.201:8195"),
		PCBJamUpstream: envDefault("PADSTACK_PCBJAM_UPSTREAM", "http://192.168.4.202:3048"),
		OTPSecret:      []byte(os.Getenv("PADSTACK_OTP_SECRET")),
	}
	return cfg, cfg.validate()
}

func (c *Config) applyDefaults() {
	if c.ListenAddr == "" {
		c.ListenAddr = "127.0.0.1:8080"
	}
	if c.AdminEmail == "" {
		c.AdminEmail = "admin@padstack.co.uk"
	}
	if c.SeedDomains == nil {
		c.SeedDomains = []string{"padstack.co.uk", "thebellchambers.co.uk"}
	}
	if c.SessionTTL == 0 {
		c.SessionTTL = defaultSessionTTL
	}
	if c.OTPTTL == 0 {
		c.OTPTTL = defaultOTPTTL
	}
	if c.MailMode == "" {
		c.MailMode = "smtp"
	}
	if c.passwordParams.Memory == 0 {
		c.passwordParams = defaultArgon2Params
	}
}

func (c Config) validate() error {
	if c.DBPath == "" {
		return errors.New("PADSTACK_DB is required")
	}
	if c.ProjectRoot == "" {
		return errors.New("PADSTACK_PROJECT_ROOT is required")
	}
	if !filepath.IsAbs(c.ProjectRoot) {
		return errors.New("PADSTACK_PROJECT_ROOT must be absolute")
	}
	if c.SessionTTL <= 0 || c.OTPTTL <= 0 {
		return errors.New("session and OTP TTLs must be positive")
	}
	if _, err := normalizeEmail(c.AdminEmail); err != nil {
		return fmt.Errorf("invalid admin email: %w", err)
	}
	for _, origin := range c.Origins {
		if _, err := canonicalOrigin(origin); err != nil {
			return fmt.Errorf("invalid PADSTACK_ORIGINS entry: %w", err)
		}
	}
	switch c.MailMode {
	case "file":
		if c.MailDir == "" || !filepath.IsAbs(c.MailDir) {
			return errors.New("PADSTACK_MAIL_DIR must be an absolute path in file mail mode")
		}
	case "smtp":
		if c.SMTPAddr == "" || c.MailFrom == "" {
			return errors.New("PADSTACK_SMTP_ADDR and PADSTACK_MAIL_FROM are required in SMTP mode")
		}
		if _, err := normalizeEmail(c.MailFrom); err != nil {
			return errors.New("PADSTACK_MAIL_FROM must be a plain email address")
		}
	default:
		return errors.New("PADSTACK_MAIL_MODE must be smtp or file")
	}
	if len(c.IdentitySecret) != 0 && len(c.IdentitySecret) < 32 {
		return errors.New("PADSTACK_IDENTITY_SECRET must contain at least 32 bytes")
	}
	for name, value := range map[string]string{
		"PADSTACK_PI_BROKER_URL":    c.PIBrokerURL,
		"PADSTACK_SYSON_BROKER_URL": c.SysONBrokerURL,
		"PADSTACK_PCBJAM_UPSTREAM":  c.PCBJamUpstream,
	} {
		if value == "" {
			continue
		}
		parsed, err := url.Parse(value)
		if err != nil || parsed.Scheme != "http" || parsed.Host == "" || parsed.Path != "" || parsed.RawQuery != "" || parsed.Fragment != "" {
			return fmt.Errorf("%s must be an http origin without a path", name)
		}
	}
	if len(c.OTPSecret) != 0 && len(c.OTPSecret) < 32 {
		return errors.New("PADSTACK_OTP_SECRET must contain at least 32 bytes")
	}
	return nil
}

func envDefault(key, fallback string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return fallback
}

func envBool(key string, fallback bool) (bool, error) {
	value := os.Getenv(key)
	if value == "" {
		return fallback, nil
	}
	parsed, err := strconv.ParseBool(value)
	if err != nil {
		return false, fmt.Errorf("%s must be a boolean", key)
	}
	return parsed, nil
}

func envDuration(key string, fallback time.Duration) (time.Duration, error) {
	value := os.Getenv(key)
	if value == "" {
		return fallback, nil
	}
	parsed, err := time.ParseDuration(value)
	if err != nil || parsed <= 0 {
		return 0, fmt.Errorf("%s must be a positive Go duration", key)
	}
	return parsed, nil
}

func splitEnv(value string) []string {
	if strings.TrimSpace(value) == "" {
		return []string{}
	}
	parts := strings.Split(value, ",")
	result := make([]string, 0, len(parts))
	for _, part := range parts {
		if item := strings.TrimSpace(part); item != "" {
			result = append(result, item)
		}
	}
	return result
}

func normalizeEmail(value string) (string, error) {
	value = strings.TrimSpace(value)
	if len(value) < 3 || len(value) > 254 || strings.ContainsAny(value, "\r\n\x00") {
		return "", errors.New("invalid email")
	}
	address, err := mail.ParseAddress(value)
	if err != nil || address.Address != value || strings.Count(value, "@") != 1 {
		return "", errors.New("invalid email")
	}
	parts := strings.Split(value, "@")
	local, domain := parts[0], strings.ToLower(parts[1])
	if local == "" || len(local) > 64 || !validDomain(domain) {
		return "", errors.New("invalid email")
	}
	return local + "@" + domain, nil
}

func validDomain(domain string) bool {
	if len(domain) == 0 || len(domain) > 253 || strings.HasPrefix(domain, ".") || strings.HasSuffix(domain, ".") || strings.Contains(domain, "..") {
		return false
	}
	for _, label := range strings.Split(domain, ".") {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, char := range label {
			if (char < 'a' || char > 'z') && (char < '0' || char > '9') && char != '-' {
				return false
			}
		}
	}
	return true
}

func canonicalOrigin(value string) (string, error) {
	parsed, err := url.Parse(strings.TrimSpace(value))
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" || parsed.User != nil || parsed.Path != "" || parsed.RawQuery != "" || parsed.Fragment != "" {
		return "", errors.New("origin must be an http(s) scheme and host only")
	}
	parsed.Scheme = strings.ToLower(parsed.Scheme)
	parsed.Host = strings.ToLower(parsed.Host)
	return parsed.Scheme + "://" + parsed.Host, nil
}
