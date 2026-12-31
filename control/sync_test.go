package control

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"testing"
)

func TestSyncStatusAndMergedResolution(t *testing.T) {
	e := newTestEnv(t)
	admin := e.admin(t)
	project := e.createProject(t, admin, "sync resolution")
	root := filepath.Join(filepath.Dir(e.app.cfg.DBPath), "syson-sync", project.ID)
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	status := syncStatus{State: "conflict", ProjectID: project.ID, UpdatedAt: 1, Conflict: &syncConflict{DocumentID: "11111111-1111-4111-8111-111111111111", Path: "main.sysml", Message: "test"}}
	content, _ := json.Marshal(status)
	if err := os.WriteFile(filepath.Join(root, "status.json"), content, 0o600); err != nil {
		t.Fatal(err)
	}
	response := e.do(t, admin.Client, http.MethodGet, "/api/projects/"+project.ID+"/sync", nil)
	requireStatus(t, response, http.StatusOK)
	response = e.do(t, admin.Client, http.MethodPost, "/api/projects/"+project.ID+"/sync/resolve", map[string]any{"action": "save_merged", "text": "package Resolved {\n}\n"})
	requireStatus(t, response, http.StatusAccepted)
	model, err := os.ReadFile(filepath.Join(e.app.cfg.ProjectRoot, project.ID, "Model", "main.sysml"))
	if err != nil || string(model) != "package Resolved {\n}\n" {
		t.Fatalf("merged model: %q %v", model, err)
	}
	resolution, err := os.ReadFile(filepath.Join(root, "resolution.json"))
	if err != nil || string(resolution) != `{"action":"keep_file"}` {
		t.Fatalf("resolution: %s %v", resolution, err)
	}
}

func TestModelRelativeValidation(t *testing.T) {
	for _, invalid := range []string{"", "/main.sysml", "../main.sysml", "nested/../main.sysml", ".hidden.sysml", "main.txt", "nested//main.sysml", `nested\main.sysml`} {
		if err := validateModelRelative(invalid); err == nil {
			t.Errorf("invalid path accepted: %q", invalid)
		}
	}
	for _, valid := range []string{"main.sysml", "nested/main.sysml"} {
		if err := validateModelRelative(valid); err != nil {
			t.Errorf("valid path rejected: %q: %v", valid, err)
		}
	}
}
