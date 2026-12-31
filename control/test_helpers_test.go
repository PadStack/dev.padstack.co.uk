package control

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"
)

const (
	testAdminPassword = "admin-password-123"
	testPassword      = "correct-horse-123"
)

type testEnv struct {
	app     *App
	server  *httptest.Server
	dir     string
	mailDir string
}

type testResponse struct {
	Status int
	Header http.Header
	Body   []byte
}

func newTestEnv(t *testing.T) *testEnv {
	t.Helper()
	dir := t.TempDir()
	cfg := Config{
		DBPath:        filepath.Join(dir, "control.db"),
		ProjectRoot:   filepath.Join(dir, "projects"),
		AdminEmail:    "admin@padstack.co.uk",
		AdminPassword: testAdminPassword,
		SeedDomains:   []string{"padstack.co.uk", "thebellchambers.co.uk"},
		SeedEmails:    []string{"individual@example.net"},
		SessionTTL:    time.Hour,
		OTPTTL:        10 * time.Minute,
		CookieSecure:  false,
		MailMode:      "file",
		MailDir:       filepath.Join(dir, "outbound-mail"),
	}
	cfg.passwordParams = argon2Params{Memory: 1024, Iterations: 1, Parallelism: 1, SaltLength: 16, KeyLength: 32}
	app, err := New(context.Background(), cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = app.Close() })
	server := httptest.NewServer(app.Handler())
	t.Cleanup(server.Close)
	return &testEnv{app: app, server: server, dir: dir, mailDir: cfg.MailDir}
}

func (e *testEnv) client(t *testing.T) *http.Client {
	t.Helper()
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	return &http.Client{Jar: jar, Timeout: 10 * time.Second}
}

func (e *testEnv) do(t *testing.T, client *http.Client, method, path string, body any) testResponse {
	t.Helper()
	var input io.Reader
	if method == http.MethodPost || method == http.MethodPatch || method == http.MethodPut || method == http.MethodDelete {
		if body == nil {
			body = map[string]any{}
		}
		encoded, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		input = bytes.NewReader(encoded)
	}
	request, err := http.NewRequest(method, e.server.URL+path, input)
	if err != nil {
		t.Fatal(err)
	}
	if input != nil {
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set(jsonHeader, "1")
		request.Header.Set("Origin", e.server.URL)
	}
	response, err := client.Do(request)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer response.Body.Close()
	content, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	return testResponse{Status: response.StatusCode, Header: response.Header.Clone(), Body: content}
}

func (e *testEnv) rawDo(t *testing.T, client *http.Client, request *http.Request) testResponse {
	t.Helper()
	response, err := client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	content, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	return testResponse{Status: response.StatusCode, Header: response.Header.Clone(), Body: content}
}

func requireStatus(t *testing.T, response testResponse, expected int) {
	t.Helper()
	if response.Status != expected {
		t.Fatalf("unexpected status: got %d want %d; body=%s", response.Status, expected, response.Body)
	}
}

func decodeResponse[T any](t *testing.T, response testResponse) T {
	t.Helper()
	var value T
	if err := json.Unmarshal(response.Body, &value); err != nil {
		t.Fatalf("decode response %q: %v", response.Body, err)
	}
	return value
}

type testAccount struct {
	Email    string
	Password string
	User     User
	Client   *http.Client
}

func (e *testEnv) login(t *testing.T, email, password string) (*http.Client, testResponse) {
	t.Helper()
	client := e.client(t)
	response := e.do(t, client, http.MethodPost, "/api/auth/login", map[string]any{"email": email, "password": password})
	return client, response
}

func (e *testEnv) register(t *testing.T, client *http.Client, email string) testResponse {
	t.Helper()
	return e.do(t, client, http.MethodPost, "/api/auth/register", map[string]any{"email": email, "password": testPassword})
}

func (e *testEnv) createAccount(t *testing.T, email string) testAccount {
	t.Helper()
	client := e.client(t)
	response := e.register(t, client, email)
	requireStatus(t, response, http.StatusAccepted)
	code := e.latestCode(t, email, "verification code")
	response = e.do(t, client, http.MethodPost, "/api/auth/verify", map[string]any{"email": email, "otp": code})
	requireStatus(t, response, http.StatusOK)
	response = e.do(t, client, http.MethodGet, "/api/auth/me", nil)
	requireStatus(t, response, http.StatusOK)
	user := decodeResponse[User](t, response)
	return testAccount{Email: email, Password: testPassword, User: user, Client: client}
}

func (e *testEnv) admin(t *testing.T) testAccount {
	t.Helper()
	client, response := e.login(t, "admin@padstack.co.uk", testAdminPassword)
	requireStatus(t, response, http.StatusOK)
	user := decodeResponse[User](t, response)
	return testAccount{Email: user.Email, Password: testAdminPassword, User: user, Client: client}
}

type storedMail struct {
	path    string
	modTime time.Time
	content string
}

var codePattern = regexp.MustCompile(`code is: ([0-9]{6})`)

func (e *testEnv) latestCode(t *testing.T, recipient, kind string) string {
	t.Helper()
	entries, err := os.ReadDir(e.mailDir)
	if err != nil {
		t.Fatal(err)
	}
	var matches []storedMail
	for _, entry := range entries {
		path := filepath.Join(e.mailDir, entry.Name())
		content, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(content), "To: "+recipient+"\r\n") || !strings.Contains(string(content), kind) {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			t.Fatal(err)
		}
		matches = append(matches, storedMail{path: path, modTime: info.ModTime(), content: string(content)})
	}
	if len(matches) == 0 {
		t.Fatalf("no %s mail for %s", kind, recipient)
	}
	sort.Slice(matches, func(i, j int) bool {
		if matches[i].modTime.Equal(matches[j].modTime) {
			return matches[i].path > matches[j].path
		}
		return matches[i].modTime.After(matches[j].modTime)
	})
	match := codePattern.FindStringSubmatch(matches[0].content)
	if len(match) != 2 {
		t.Fatalf("mail has no OTP: %s", matches[0].content)
	}
	return match[1]
}

func (e *testEnv) mailCount(t *testing.T) int {
	t.Helper()
	entries, err := os.ReadDir(e.mailDir)
	if err != nil {
		t.Fatal(err)
	}
	return len(entries)
}

func (e *testEnv) createProject(t *testing.T, account testAccount, name string) Project {
	t.Helper()
	response := e.do(t, account.Client, http.MethodPost, "/api/projects", map[string]any{"name": name, "description": "integration test"})
	requireStatus(t, response, http.StatusCreated)
	return decodeResponse[Project](t, response)
}

func (e *testEnv) addMember(t *testing.T, owner testAccount, projectID, userID string) testResponse {
	t.Helper()
	return e.do(t, owner.Client, http.MethodPost, fmt.Sprintf("/api/projects/%s/members", projectID), map[string]any{"user_id": userID, "role": "editor"})
}
