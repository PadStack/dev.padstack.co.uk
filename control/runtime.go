package control

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

type workspaceCacheEntry struct {
	projectID   string
	upstream    string
	accessToken string
	expires     time.Time
}

type workspaceCache struct {
	mu      sync.RWMutex
	entries map[string]workspaceCacheEntry
}

func newWorkspaceCache() *workspaceCache {
	return &workspaceCache{entries: make(map[string]workspaceCacheEntry)}
}

func (c *workspaceCache) get(userID, projectID string, now time.Time) (string, string, bool) {
	c.mu.RLock()
	entry, ok := c.entries[userID]
	c.mu.RUnlock()
	if !ok || entry.projectID != projectID || now.After(entry.expires) {
		return "", "", false
	}
	return entry.upstream, entry.accessToken, true
}

func (c *workspaceCache) put(userID, projectID, upstream, accessToken string, now time.Time) {
	c.mu.Lock()
	c.entries[userID] = workspaceCacheEntry{projectID: projectID, upstream: upstream, accessToken: accessToken, expires: now.Add(30 * time.Second)}
	c.mu.Unlock()
}

func (c *workspaceCache) clear(userID string) {
	c.mu.Lock()
	delete(c.entries, userID)
	c.mu.Unlock()
}

type piWorkspace struct {
	UserID      string `json:"user_id"`
	ProjectID   string `json:"project_id"`
	Upstream    string `json:"upstream"`
	Status      string `json:"status"`
	AccessToken string `json:"access_token"`
}

type sysONWorkspace struct {
	ProjectID      string `json:"project_id"`
	SysONProjectID string `json:"syson_project_id"`
	Upstream       string `json:"upstream"`
	Status         string `json:"status"`
}

func brokerURL(raw, suffix string) (string, error) {
	base, err := url.Parse(raw)
	if err != nil || base.Scheme != "http" || base.Host == "" || base.Path != "" {
		return "", errors.New("invalid runtime broker URL")
	}
	return base.String() + suffix, nil
}

func validateWorkerUpstream(raw, brokerRaw string, pi bool) (string, error) {
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Scheme != "http" || parsed.Host == "" || parsed.Path != "" || parsed.RawQuery != "" || parsed.Fragment != "" {
		return "", errors.New("worker returned an invalid upstream")
	}
	broker, _ := url.Parse(brokerRaw)
	if broker == nil || parsed.Hostname() != broker.Hostname() {
		return "", errors.New("worker returned an unexpected upstream host")
	}
	port, err := strconv.Atoi(parsed.Port())
	if err != nil || port < 1024 || port > 65535 || (pi && (port < 8200 || port > 8204)) {
		return "", errors.New("worker returned an unexpected upstream port")
	}
	return parsed.String(), nil
}

type runtimeStatusError struct {
	status int
}

func (e *runtimeStatusError) Error() string {
	return fmt.Sprintf("runtime broker returned HTTP %d", e.status)
}

func (a *App) runtimeRequest(ctx context.Context, method, endpoint, token string, body any, result any) error {
	var reader io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return err
		}
		reader = bytes.NewReader(encoded)
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, reader)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := a.runtimeHTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64*1024))
		return &runtimeStatusError{status: resp.StatusCode}
	}
	if result != nil {
		return json.NewDecoder(io.LimitReader(resp.Body, 1024*1024)).Decode(result)
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64*1024))
	return nil
}

func validWorkerToken(token string) bool {
	decoded, err := hex.DecodeString(token)
	return err == nil && len(decoded) == 32
}

func (a *App) allocatePi(ctx context.Context, userID, projectID string) (string, error) {
	if a.cfg.PIBrokerURL == "" {
		return "", nil
	}
	if a.cfg.AgentToken == "" {
		return "", errors.New("Pi broker authentication is not configured")
	}
	endpoint, err := brokerURL(a.cfg.PIBrokerURL, "/v1/workspaces/"+userID)
	if err != nil {
		return "", err
	}
	var workspace piWorkspace
	if err := a.runtimeRequest(ctx, http.MethodPut, endpoint, a.cfg.AgentToken, map[string]string{"project_id": projectID}, &workspace); err != nil {
		return "", err
	}
	if workspace.UserID != userID || workspace.ProjectID != projectID {
		return "", errors.New("Pi broker returned mismatched workspace identity")
	}
	upstream, err := validateWorkerUpstream(workspace.Upstream, a.cfg.PIBrokerURL, true)
	if err != nil || !validWorkerToken(workspace.AccessToken) {
		return "", errors.New("Pi broker returned invalid workspace credentials")
	}
	a.workspaceCache.put(userID, projectID, upstream, workspace.AccessToken, a.now())
	return upstream, nil
}

func (a *App) stopPi(ctx context.Context, userID string) error {
	a.workspaceCache.clear(userID)
	if a.cfg.PIBrokerURL == "" {
		return nil
	}
	endpoint, err := brokerURL(a.cfg.PIBrokerURL, "/v1/workspaces/"+userID)
	if err != nil {
		return err
	}
	err = a.runtimeRequest(ctx, http.MethodDelete, endpoint, a.cfg.AgentToken, nil, nil)
	var statusErr *runtimeStatusError
	if errors.As(err, &statusErr) && statusErr.status == http.StatusNotFound {
		return nil
	}
	return err
}

func (a *App) piUpstream(ctx context.Context, userID, projectID string) (string, string, error) {
	if upstream, accessToken, ok := a.workspaceCache.get(userID, projectID, a.now()); ok {
		return upstream, accessToken, nil
	}
	endpoint, err := brokerURL(a.cfg.PIBrokerURL, "/v1/workspaces/"+userID)
	if err != nil {
		return "", "", err
	}
	var workspace piWorkspace
	if err := a.runtimeRequest(ctx, http.MethodGet, endpoint, a.cfg.AgentToken, nil, &workspace); err != nil {
		return "", "", err
	}
	if workspace.UserID != userID || workspace.ProjectID != projectID {
		return "", "", errors.New("Pi broker selection does not match the control-plane selection")
	}
	if workspace.Status != "active" {
		var restarted piWorkspace
		if err := a.runtimeRequest(ctx, http.MethodPut, endpoint, a.cfg.AgentToken, map[string]string{"project_id": projectID}, &restarted); err != nil {
			return "", "", err
		}
		if restarted.UserID != userID || restarted.ProjectID != projectID {
			return "", "", errors.New("Pi broker returned mismatched restarted workspace")
		}
		workspace = restarted
	}
	upstream, err := validateWorkerUpstream(workspace.Upstream, a.cfg.PIBrokerURL, true)
	if err != nil || !validWorkerToken(workspace.AccessToken) {
		return "", "", errors.New("Pi broker returned invalid workspace credentials")
	}
	a.workspaceCache.put(userID, projectID, upstream, workspace.AccessToken, a.now())
	return upstream, workspace.AccessToken, nil
}

func (a *App) allocateSysON(ctx context.Context, projectID string) (sysONWorkspace, error) {
	if a.cfg.SysONBrokerURL == "" {
		return sysONWorkspace{}, nil
	}
	if a.cfg.AgentToken == "" {
		return sysONWorkspace{}, errors.New("SysON broker authentication is not configured")
	}
	endpoint, err := brokerURL(a.cfg.SysONBrokerURL, "/v1/projects/"+projectID)
	if err != nil {
		return sysONWorkspace{}, err
	}
	var workspace sysONWorkspace
	if err := a.runtimeRequest(ctx, http.MethodPut, endpoint, a.cfg.AgentToken, map[string]string{}, &workspace); err != nil {
		return sysONWorkspace{}, err
	}
	if workspace.ProjectID != projectID || !validUUID(workspace.SysONProjectID) {
		return sysONWorkspace{}, errors.New("SysON broker returned mismatched project identity")
	}
	upstream, err := validateWorkerUpstream(workspace.Upstream, a.cfg.SysONBrokerURL, false)
	if err != nil {
		return sysONWorkspace{}, err
	}
	workspace.Upstream = upstream
	var currentUpstream string
	err = a.db.QueryRowContext(ctx, "SELECT syson_upstream FROM project_runtimes WHERE project_id = ?", projectID).Scan(&currentUpstream)
	if err == nil && currentUpstream == upstream {
		return workspace, nil
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return sysONWorkspace{}, err
	}
	if _, err := a.db.ExecContext(ctx, `INSERT INTO project_runtimes(project_id, syson_project_id, syson_upstream, updated_at)
		VALUES (?, ?, ?, ?) ON CONFLICT(project_id) DO UPDATE SET syson_project_id = excluded.syson_project_id,
		syson_upstream = excluded.syson_upstream, updated_at = excluded.updated_at`, projectID, workspace.SysONProjectID, upstream, a.now().Unix()); err != nil {
		return sysONWorkspace{}, err
	}
	return workspace, nil
}

func (a *App) stopSysON(ctx context.Context, projectID string) error {
	if a.cfg.SysONBrokerURL == "" {
		return nil
	}
	endpoint, err := brokerURL(a.cfg.SysONBrokerURL, "/v1/projects/"+projectID)
	if err != nil {
		return err
	}
	err = a.runtimeRequest(ctx, http.MethodDelete, endpoint, a.cfg.AgentToken, nil, nil)
	var statusErr *runtimeStatusError
	if errors.As(err, &statusErr) && statusErr.status == http.StatusNotFound {
		return nil
	}
	return err
}

func (a *App) purgeSysON(ctx context.Context, projectID string) error {
	if a.cfg.SysONBrokerURL == "" {
		return nil
	}
	endpoint, err := brokerURL(a.cfg.SysONBrokerURL, "/v1/projects/"+projectID+"/purge")
	if err != nil {
		return err
	}
	return a.runtimeRequest(ctx, http.MethodPost, endpoint, a.cfg.AgentToken, map[string]string{}, nil)
}

func (a *App) prepareWorkspace(ctx context.Context, userID, projectID string) error {
	if _, err := a.allocatePi(ctx, userID, projectID); err != nil {
		return fmt.Errorf("allocate Pi workspace: %w", err)
	}
	if _, err := a.allocateSysON(ctx, projectID); err != nil {
		_ = a.stopPi(ctx, userID)
		return fmt.Errorf("allocate SysON workspace: %w", err)
	}
	return nil
}

func (a *App) stopProjectWorkers(ctx context.Context, projectID string) error {
	if a.cfg.PIBrokerURL == "" {
		return nil
	}
	rows, err := a.db.QueryContext(ctx, "SELECT user_id FROM user_selections WHERE project_id = ?", projectID)
	if err != nil {
		return err
	}
	defer rows.Close()
	var users []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return err
		}
		users = append(users, id)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, userID := range users {
		if err := a.stopPi(ctx, userID); err != nil {
			return fmt.Errorf("stop project worker: %w", err)
		}
	}
	return nil
}

func (a *App) selectedProject(ctx context.Context, userID string) (Project, error) {
	return scanProject(a.db.QueryRowContext(ctx, projectQuery+" WHERE us.project_id IS NOT NULL AND p.status = 'active'", userID, userID))
}

func (a *App) handleWorkspace(w http.ResponseWriter, r *http.Request, user User) {
	project, err := a.selectedProject(r.Context(), user.ID)
	if errors.Is(err, sql.ErrNoRows) {
		writeJSON(w, http.StatusOK, map[string]any{"project": nil})
		return
	}
	if err != nil {
		a.internalError(w, "load selected workspace", err)
		return
	}
	var runtime sysONWorkspace
	err = a.db.QueryRowContext(r.Context(), "SELECT project_id, syson_project_id, syson_upstream FROM project_runtimes WHERE project_id = ?", project.ID).
		Scan(&runtime.ProjectID, &runtime.SysONProjectID, &runtime.Upstream)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		a.internalError(w, "load workspace runtime", err)
		return
	}
	response := map[string]any{
		"project": project,
		"applications": map[string]string{
			"pcbjam": "/pcbjam/padstack/projects/" + project.ID + "/",
			"pi":     "/pi/",
		},
	}
	if runtime.SysONProjectID != "" {
		response["applications"].(map[string]string)["syson"] = "/syson/projects/" + runtime.SysONProjectID + "/edit"
	}
	writeJSON(w, http.StatusOK, response)
}

func (a *App) identityJWT(user User, project Project) (string, error) {
	if len(a.cfg.IdentitySecret) < 32 {
		return "", errors.New("application identity signing is not configured")
	}
	header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"HS256","typ":"JWT"}`))
	now := a.now()
	claims, err := json.Marshal(map[string]any{
		"sub": user.ID, "project": project.ID, "role": project.Role,
		"iat": now.Unix(), "exp": now.Add(2 * time.Minute).Unix(),
	})
	if err != nil {
		return "", err
	}
	payload := base64.RawURLEncoding.EncodeToString(claims)
	mac := hmac.New(sha256.New, []byte(a.cfg.IdentitySecret))
	_, _ = mac.Write([]byte(header + "." + payload))
	signature := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	return header + "." + payload + "." + signature, nil
}

func (a *App) proxyApplication(application, prefix string) http.Handler {
	return a.requireAuth(func(w http.ResponseWriter, r *http.Request, user User) {
		project, err := a.selectedProject(r.Context(), user.ID)
		if errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusConflict, "select a project before opening an application")
			return
		}
		if err != nil {
			a.internalError(w, "authorize application workspace", err)
			return
		}
		var upstream string
		var workerToken string
		switch application {
		case "pcbjam":
			upstream = a.cfg.PCBJamUpstream
		case "pi":
			upstream, workerToken, err = a.piUpstream(r.Context(), user.ID, project.ID)
		case "syson":
			var runtime sysONWorkspace
			runtime, err = a.allocateSysON(r.Context(), project.ID)
			upstream = runtime.Upstream
		default:
			err = errors.New("unknown application")
		}
		if err != nil || upstream == "" {
			if errors.Is(err, sql.ErrNoRows) {
				writeError(w, http.StatusServiceUnavailable, "project runtime is not provisioned")
				return
			}
			if err != nil {
				a.internalError(w, "resolve application runtime", err)
				return
			}
			writeError(w, http.StatusServiceUnavailable, "application runtime is unavailable")
			return
		}
		target, err := url.Parse(upstream)
		if err != nil {
			a.internalError(w, "parse application upstream", err)
			return
		}
		var identity string
		if application == "pcbjam" {
			identity, err = a.identityJWT(user, project)
			if err != nil {
				a.internalError(w, "sign application identity", err)
				return
			}
		}
		originalHost := r.Host
		originalProto := r.Header.Get("X-Forwarded-Proto")
		if originalProto == "" {
			originalProto = "https"
		}
		proxy := &httputil.ReverseProxy{
			Director: func(req *http.Request) {
				req.URL.Scheme = target.Scheme
				req.URL.Host = target.Host
				req.URL.Path = strings.TrimPrefix(req.URL.Path, prefix)
				if req.URL.Path == "" || req.URL.Path[0] != '/' {
					req.URL.Path = "/" + req.URL.Path
				}
				req.Host = originalHost
				req.Header.Del("X-Padstack-Identity")
				req.Header.Del("X-Padstack-Worker-Token")
				req.Header.Set("X-Forwarded-Host", originalHost)
				req.Header.Set("X-Forwarded-Proto", originalProto)
				if identity != "" {
					req.Header.Set("X-PadStack-Identity", identity)
				}
				if workerToken != "" {
					req.Header.Set("X-PadStack-Worker-Token", workerToken)
				}
			},
			ErrorHandler: func(w http.ResponseWriter, req *http.Request, proxyErr error) {
				log.Printf("application proxy failed app=%q error=%v", application, proxyErr)
				writeError(w, http.StatusBadGateway, "application upstream unavailable")
			},
		}
		proxy.ServeHTTP(w, r)
	})
}
