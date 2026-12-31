package control

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestWorkspaceSelectionAndApplicationProxy(t *testing.T) {
	e := newTestEnv(t)
	admin := e.admin(t)
	project := e.createProject(t, admin, "runtime integration")
	nativeID := "11111111-1111-4111-8111-111111111111"
	secret := "0123456789abcdef0123456789abcdef0123456789abcdef"

	var piCalls atomic.Int32
	var sysonCalls atomic.Int32
	var receivedIdentity atomic.Value
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/scopes/padstack/projects/"+project.ID {
			t.Errorf("unexpected upstream path: %s", r.URL.Path)
		}
		receivedIdentity.Store(r.Header.Get("X-PadStack-Identity"))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer upstream.Close()
	broker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer agent-secret" {
			t.Errorf("missing broker authorization")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.Method + " " + r.URL.Path {
		case http.MethodPut + " /v1/workspaces/" + admin.User.ID:
			piCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{"user_id": admin.User.ID, "project_id": project.ID, "upstream": "http://127.0.0.1:8200", "status": "active", "access_token": strings.Repeat("a", 64)})
		case http.MethodPut + " /v1/projects/" + project.ID:
			sysonCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{"project_id": project.ID, "syson_project_id": nativeID, "upstream": "http://127.0.0.1:8080", "status": "active"})
		default:
			t.Errorf("unexpected broker request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer broker.Close()

	e.app.cfg.IdentitySecret = secret
	e.app.cfg.AgentToken = "agent-secret"
	e.app.cfg.PIBrokerURL = broker.URL
	e.app.cfg.SysONBrokerURL = broker.URL
	e.app.cfg.PCBJamUpstream = upstream.URL
	response := e.do(t, admin.Client, http.MethodPost, "/api/projects/"+project.ID+"/select", map[string]any{})
	requireStatus(t, response, http.StatusOK)
	if piCalls.Load() != 1 || sysonCalls.Load() != 1 {
		t.Fatalf("runtime allocations: Pi=%d SysON=%d", piCalls.Load(), sysonCalls.Load())
	}
	var storedNative string
	if err := e.app.db.QueryRowContext(context.Background(), "SELECT syson_project_id FROM project_runtimes WHERE project_id = ?", project.ID).Scan(&storedNative); err != nil || storedNative != nativeID {
		t.Fatalf("runtime registration: %q %v", storedNative, err)
	}
	response = e.do(t, admin.Client, http.MethodGet, "/api/workspace", nil)
	requireStatus(t, response, http.StatusOK)
	workspace := decodeResponse[map[string]any](t, response)
	applications := workspace["applications"].(map[string]any)
	if applications["syson"] != "/syson/projects/"+nativeID+"/edit" || applications["pi"] != "/pi/" {
		t.Fatalf("unexpected workspace URLs: %#v", applications)
	}

	response = e.do(t, admin.Client, http.MethodGet, "/pcbjam/api/scopes/padstack/projects/"+project.ID, nil)
	requireStatus(t, response, http.StatusOK)
	token, _ := receivedIdentity.Load().(string)
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		t.Fatalf("invalid identity token: %q", token)
	}
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte(parts[0] + "." + parts[1]))
	expected := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	if !hmac.Equal([]byte(parts[2]), []byte(expected)) {
		t.Fatal("identity signature mismatch")
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		t.Fatal(err)
	}
	var claims map[string]any
	if err := json.Unmarshal(payload, &claims); err != nil {
		t.Fatal(err)
	}
	if claims["sub"] != admin.User.ID || claims["project"] != project.ID || claims["role"] != "owner" {
		t.Fatalf("unexpected claims: %#v", claims)
	}
}

func TestSysONProxyFailsClosedWithoutProjectRuntime(t *testing.T) {
	e := newTestEnv(t)
	admin := e.admin(t)
	project := e.createProject(t, admin, "no runtime")
	response := e.do(t, admin.Client, http.MethodPost, "/api/projects/"+project.ID+"/select", map[string]any{})
	requireStatus(t, response, http.StatusOK)
	response = e.do(t, admin.Client, http.MethodGet, "/syson/", nil)
	requireStatus(t, response, http.StatusServiceUnavailable)
}

func TestWorkerUpstreamValidation(t *testing.T) {
	broker := "http://192.168.4.203:8193"
	for _, valid := range []string{"http://192.168.4.203:8200", "http://192.168.4.203:8204"} {
		if _, err := validateWorkerUpstream(valid, broker, true); err != nil {
			t.Errorf("valid upstream rejected: %s: %v", valid, err)
		}
	}
	for _, invalid := range []string{"https://192.168.4.203:8200", "http://127.0.0.1:8200", "http://192.168.4.203:8192", "http://192.168.4.203:8200/path"} {
		if _, err := validateWorkerUpstream(invalid, broker, true); err == nil {
			t.Errorf("invalid upstream accepted: %s", invalid)
		}
	}
	if _, err := brokerURL("https://example.invalid", "/v1"); err == nil {
		t.Error("TLS broker URL unexpectedly accepted for the current plain-LAN agent contract")
	}
}
