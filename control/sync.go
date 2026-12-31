package control

import (
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"
)

type syncConflict struct {
	DocumentID string `json:"document_id"`
	Path       string `json:"path"`
	Message    string `json:"message"`
}

type syncStatus struct {
	State     string        `json:"state"`
	ProjectID string        `json:"project_id"`
	UpdatedAt int64         `json:"updated_at"`
	Message   string        `json:"message,omitempty"`
	Conflict  *syncConflict `json:"conflict,omitempty"`
}

func (a *App) syncStateRoot(projectID string) (string, error) {
	if !validUUID(projectID) {
		return "", errors.New("invalid project")
	}
	return filepath.Join(filepath.Dir(a.cfg.DBPath), "syson-sync", projectID), nil
}

func (a *App) readSyncStatus(projectID string) (syncStatus, error) {
	root, err := a.syncStateRoot(projectID)
	if err != nil {
		return syncStatus{}, err
	}
	content, err := os.ReadFile(filepath.Join(root, "status.json"))
	if os.IsNotExist(err) {
		return syncStatus{State: "pending", ProjectID: projectID}, nil
	}
	if err != nil {
		return syncStatus{}, err
	}
	var status syncStatus
	if err := json.Unmarshal(content, &status); err != nil {
		return syncStatus{}, err
	}
	if status.ProjectID != projectID {
		return syncStatus{}, errors.New("sync status project mismatch")
	}
	switch status.State {
	case "pending", "synced", "conflict", "error", "resolution_pending":
	default:
		return syncStatus{}, errors.New("invalid sync state")
	}
	if status.State == "conflict" && status.Conflict != nil {
		if err := validateModelRelative(status.Conflict.Path); err != nil {
			return syncStatus{}, err
		}
	}
	return status, nil
}

func (a *App) handleSyncStatus(w http.ResponseWriter, r *http.Request, user User) {
	_, ok := a.projectAccess(w, r, user, false)
	if !ok {
		return
	}
	status, err := a.readSyncStatus(r.PathValue("id"))
	if err != nil {
		a.internalError(w, "read model sync status", err)
		return
	}
	writeJSON(w, http.StatusOK, status)
}

func validateModelRelative(value string) error {
	if value == "" || strings.ContainsRune(value, '\x00') || strings.Contains(value, "\\") || strings.HasPrefix(value, "/") {
		return errors.New("invalid model path")
	}
	for _, part := range strings.Split(value, "/") {
		if part == "" || part == "." || part == ".." || strings.HasPrefix(part, ".") {
			return errors.New("invalid model path")
		}
	}
	if !strings.HasSuffix(value, ".sysml") {
		return errors.New("model path must name a .sysml document")
	}
	return nil
}

func (a *App) resolveProjectModelPath(projectID, relative string) (string, error) {
	if err := validateModelRelative(relative); err != nil {
		return "", err
	}
	project, err := a.secureProjectPath(projectID)
	if err != nil {
		return "", err
	}
	model := filepath.Join(project, "Model")
	if err := os.MkdirAll(model, 0o700); err != nil {
		return "", err
	}
	if info, err := os.Lstat(model); err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return "", errors.New("unsafe Model directory")
	}
	path := filepath.Join(model, filepath.FromSlash(relative))
	parent := filepath.Dir(path)
	rel, err := filepath.Rel(model, parent)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		return "", errors.New("model path escapes Model")
	}
	current := model
	if rel != "." {
		for _, part := range strings.Split(rel, string(os.PathSeparator)) {
			current = filepath.Join(current, part)
			info, err := os.Lstat(current)
			if os.IsNotExist(err) {
				if err := os.Mkdir(current, 0o700); err != nil {
					return "", err
				}
				continue
			}
			if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
				return "", errors.New("unsafe model parent")
			}
		}
	}
	return path, nil
}

func writeAtomicFile(path string, content []byte) error {
	temporary := path + ".padstack-tmp"
	file, err := os.OpenFile(temporary, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	remove := true
	defer func() {
		file.Close()
		if remove {
			_ = os.Remove(temporary)
		}
	}()
	if _, err := file.Write(content); err != nil {
		return err
	}
	if err := file.Sync(); err != nil {
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	if err := os.Rename(temporary, path); err != nil {
		return err
	}
	remove = false
	return nil
}

func (a *App) handleSyncResolve(w http.ResponseWriter, r *http.Request, user User) {
	project, ok := a.projectAccess(w, r, user, false)
	if !ok || !requireActiveProject(w, project) {
		return
	}
	var request struct {
		Action string `json:"action"`
		Text   string `json:"text"`
	}
	if !decodeJSON(w, r, &request) {
		return
	}
	if request.Action != "keep_file" && request.Action != "keep_syson" && request.Action != "save_merged" {
		writeError(w, http.StatusBadRequest, "invalid sync resolution")
		return
	}
	status, err := a.readSyncStatus(project.ID)
	if err != nil {
		a.internalError(w, "read conflict before resolution", err)
		return
	}
	if status.State != "conflict" || status.Conflict == nil {
		writeError(w, http.StatusConflict, "project has no model conflict to resolve")
		return
	}
	if request.Action == "save_merged" {
		if !utf8.ValidString(request.Text) || len(request.Text) == 0 || len(request.Text) > 16*1024*1024 {
			writeError(w, http.StatusBadRequest, "merged SysML text is required and must be smaller than 16 MiB")
			return
		}
		path, err := a.resolveProjectModelPath(project.ID, status.Conflict.Path)
		if err != nil {
			a.internalError(w, "locate merged model", err)
			return
		}
		if err := writeAtomicFile(path, []byte(request.Text)); err != nil {
			a.internalError(w, "write merged model", err)
			return
		}
		request.Action = "keep_file"
	}
	root, err := a.syncStateRoot(project.ID)
	if err != nil {
		a.internalError(w, "locate sync resolution", err)
		return
	}
	if err := os.MkdirAll(root, 0o700); err != nil {
		a.internalError(w, "create sync resolution directory", err)
		return
	}
	payload, _ := json.Marshal(map[string]string{"action": request.Action})
	if err := writeAtomicFile(filepath.Join(root, "resolution.json"), payload); err != nil {
		a.internalError(w, "write sync resolution", err)
		return
	}
	writeJSON(w, http.StatusAccepted, syncStatus{State: "resolution_pending", ProjectID: project.ID, UpdatedAt: time.Now().Unix()})
}
