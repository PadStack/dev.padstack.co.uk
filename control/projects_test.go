package control

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestProjectCRUDMembershipACLAndSingleSelection(t *testing.T) {
	env := newTestEnv(t)
	owner := env.createAccount(t, "owner@padstack.co.uk")
	editor := env.createAccount(t, "editor@thebellchambers.co.uk")
	outsider := env.createAccount(t, "outsider@padstack.co.uk")
	admin := env.admin(t)
	project := env.createProject(t, owner, "First board")
	if !validUUID(project.ID) || project.Role != "owner" || project.OwnerID != owner.User.ID || project.Status != "active" {
		t.Fatalf("invalid created project: %+v", project)
	}
	assertProjectLayout(t, env.app.cfg.ProjectRoot, project.ID)

	response := env.do(t, outsider.Client, http.MethodGet, "/api/projects/"+project.ID, nil)
	requireStatus(t, response, http.StatusNotFound)
	// Administration does not implicitly grant access to private projects.
	response = env.do(t, admin.Client, http.MethodGet, "/api/projects/"+project.ID, nil)
	requireStatus(t, response, http.StatusNotFound)
	response = env.do(t, editor.Client, http.MethodGet, "/api/projects/"+project.ID, nil)
	requireStatus(t, response, http.StatusNotFound)
	response = env.do(t, outsider.Client, http.MethodPatch, "/api/projects/"+project.ID, map[string]string{"name": "stolen"})
	requireStatus(t, response, http.StatusNotFound)

	missingID, _ := randomUUID()
	response = env.addMember(t, owner, project.ID, missingID)
	requireStatus(t, response, http.StatusNotFound)
	pendingEmail := "pending-member@padstack.co.uk"
	requireStatus(t, env.register(t, env.client(t), pendingEmail), http.StatusAccepted)
	var pendingID string
	if err := env.app.db.QueryRow("SELECT id FROM users WHERE email = ?", pendingEmail).Scan(&pendingID); err != nil {
		t.Fatal(err)
	}
	response = env.addMember(t, owner, project.ID, pendingID)
	requireStatus(t, response, http.StatusConflict)
	suspended := env.createAccount(t, "suspended-member@padstack.co.uk")
	response = env.do(t, admin.Client, http.MethodPatch, "/api/admin/users/"+suspended.User.ID, map[string]string{"status": "suspended"})
	requireStatus(t, response, http.StatusOK)
	response = env.addMember(t, owner, project.ID, suspended.User.ID)
	requireStatus(t, response, http.StatusConflict)

	response = env.addMember(t, owner, project.ID, editor.User.ID)
	requireStatus(t, response, http.StatusCreated)
	response = env.addMember(t, owner, project.ID, editor.User.ID)
	requireStatus(t, response, http.StatusOK)
	response = env.do(t, editor.Client, http.MethodGet, "/api/projects/"+project.ID, nil)
	requireStatus(t, response, http.StatusOK)
	if got := decodeResponse[Project](t, response); got.Role != "editor" {
		t.Fatalf("wrong member role: %+v", got)
	}
	response = env.do(t, editor.Client, http.MethodPatch, "/api/projects/"+project.ID, map[string]string{"name": "Edited board", "description": "editor update"})
	requireStatus(t, response, http.StatusOK)
	if got := decodeResponse[Project](t, response); got.Name != "Edited board" || got.Description != "editor update" {
		t.Fatalf("editor patch failed: %+v", got)
	}
	response = env.do(t, editor.Client, http.MethodPost, "/api/projects/"+project.ID+"/archive", nil)
	requireStatus(t, response, http.StatusForbidden)
	response = env.addMember(t, editor, project.ID, outsider.User.ID)
	requireStatus(t, response, http.StatusForbidden)

	response = env.do(t, editor.Client, http.MethodGet, "/api/projects/"+project.ID+"/members", nil)
	requireStatus(t, response, http.StatusOK)
	members := decodeResponse[struct {
		Members []ProjectMember `json:"members"`
	}](t, response)
	if len(members.Members) != 2 {
		t.Fatalf("wrong members: %+v", members.Members)
	}
	response = env.do(t, owner.Client, http.MethodPatch, "/api/projects/"+project.ID+"/members/"+owner.User.ID, map[string]string{"role": "editor"})
	requireStatus(t, response, http.StatusConflict)
	response = env.do(t, owner.Client, http.MethodPatch, "/api/projects/"+project.ID+"/members/"+editor.User.ID, map[string]string{"role": "editor"})
	requireStatus(t, response, http.StatusOK)

	response = env.do(t, owner.Client, http.MethodPost, "/api/projects/"+project.ID+"/select", nil)
	requireStatus(t, response, http.StatusOK)
	response = env.do(t, editor.Client, http.MethodPost, "/api/projects/"+project.ID+"/select", nil)
	requireStatus(t, response, http.StatusOK)
	second := env.createProject(t, owner, "Second board")
	response = env.addMember(t, owner, second.ID, editor.User.ID)
	requireStatus(t, response, http.StatusCreated)
	response = env.do(t, editor.Client, http.MethodPost, "/api/projects/"+second.ID+"/select", nil)
	requireStatus(t, response, http.StatusOK)
	var selectionCount int
	if err := env.app.db.QueryRow("SELECT COUNT(*) FROM user_selections WHERE user_id = ?", editor.User.ID).Scan(&selectionCount); err != nil || selectionCount != 1 {
		t.Fatalf("user has %d selected projects", selectionCount)
	}
	response = env.do(t, editor.Client, http.MethodGet, "/api/projects", nil)
	requireStatus(t, response, http.StatusOK)
	list := decodeResponse[struct {
		Projects []Project `json:"projects"`
	}](t, response)
	var selected []string
	for _, candidate := range list.Projects {
		if candidate.Selected {
			selected = append(selected, candidate.ID)
		}
	}
	if len(selected) != 1 || selected[0] != second.ID {
		t.Fatalf("selection was not replaced: %+v", list.Projects)
	}

	response = env.do(t, editor.Client, http.MethodPost, "/api/projects/"+project.ID+"/select", nil)
	requireStatus(t, response, http.StatusOK)
	response = env.do(t, owner.Client, http.MethodDelete, "/api/projects/"+project.ID+"/members/"+owner.User.ID, nil)
	requireStatus(t, response, http.StatusConflict)
	response = env.do(t, owner.Client, http.MethodDelete, "/api/projects/"+project.ID+"/members/"+editor.User.ID, nil)
	requireStatus(t, response, http.StatusNoContent)
	response = env.do(t, editor.Client, http.MethodGet, "/api/projects/"+project.ID, nil)
	requireStatus(t, response, http.StatusNotFound)
	response = env.do(t, editor.Client, http.MethodGet, "/api/auth/me", nil)
	selection := decodeResponse[struct {
		SelectedProjectID *string `json:"selected_project_id"`
	}](t, response)
	if selection.SelectedProjectID != nil {
		t.Fatal("removed member retained a project selection")
	}

	immutable := env.do(t, owner.Client, http.MethodPatch, "/api/projects/"+second.ID, map[string]string{"id": "../../escape"})
	requireStatus(t, immutable, http.StatusBadRequest)
	invalid := env.do(t, owner.Client, http.MethodPost, "/api/projects", map[string]string{"id": "../../escape", "name": "bad"})
	requireStatus(t, invalid, http.StatusBadRequest)
	blank := env.do(t, owner.Client, http.MethodPost, "/api/projects", map[string]string{"name": "  "})
	requireStatus(t, blank, http.StatusBadRequest)
}

func TestProjectArchiveRestoreRetentionAndPurge(t *testing.T) {
	env := newTestEnv(t)
	owner := env.createAccount(t, "archive@padstack.co.uk")
	project := env.createProject(t, owner, "Archive me")
	projectPath := filepath.Join(env.app.cfg.ProjectRoot, project.ID)
	response := env.do(t, owner.Client, http.MethodPost, "/api/projects/"+project.ID+"/select", nil)
	requireStatus(t, response, http.StatusOK)
	response = env.do(t, owner.Client, http.MethodPost, "/api/projects/"+project.ID+"/archive", nil)
	requireStatus(t, response, http.StatusOK)
	archived := decodeResponse[Project](t, response)
	if archived.Status != "archived" || archived.ArchivedAt == nil || archived.PurgeAfter == nil {
		t.Fatalf("archive metadata missing: %+v", archived)
	}
	if delta := archived.PurgeAfter.Sub(*archived.ArchivedAt); delta != archiveRetention {
		t.Fatalf("retention is %s, not 7 days", delta)
	}
	if _, err := os.Stat(filepath.Join(projectPath, "README.md")); err != nil {
		t.Fatalf("archive deleted project data: %v", err)
	}
	response = env.do(t, owner.Client, http.MethodGet, "/api/auth/me", nil)
	selection := decodeResponse[struct {
		SelectedProjectID *string `json:"selected_project_id"`
	}](t, response)
	if selection.SelectedProjectID != nil {
		t.Fatal("archived project remained selected")
	}
	response = env.do(t, owner.Client, http.MethodPatch, "/api/projects/"+project.ID, map[string]string{"name": "not allowed"})
	requireStatus(t, response, http.StatusConflict)
	response = env.do(t, owner.Client, http.MethodPost, "/api/projects/"+project.ID+"/select", nil)
	requireStatus(t, response, http.StatusConflict)
	response = env.do(t, owner.Client, http.MethodPost, "/api/projects/"+project.ID+"/purge", nil)
	requireStatus(t, response, http.StatusConflict)
	if _, err := os.Stat(projectPath); err != nil {
		t.Fatal("early purge removed data")
	}

	response = env.do(t, owner.Client, http.MethodPost, "/api/projects/"+project.ID+"/restore", nil)
	requireStatus(t, response, http.StatusOK)
	restored := decodeResponse[Project](t, response)
	if restored.Status != "active" || restored.ArchivedAt != nil || restored.PurgeAfter != nil {
		t.Fatalf("restore did not clear retention metadata: %+v", restored)
	}
	response = env.do(t, owner.Client, http.MethodPost, "/api/projects/"+project.ID+"/select", nil)
	requireStatus(t, response, http.StatusOK)
	response = env.do(t, owner.Client, http.MethodPost, "/api/projects/"+project.ID+"/archive", nil)
	requireStatus(t, response, http.StatusOK)
	past := time.Now().Add(-time.Second).Unix()
	if _, err := env.app.db.Exec("UPDATE projects SET archived_at = ?, purge_after = ? WHERE id = ?", past-7*24*60*60, past, project.ID); err != nil {
		t.Fatal(err)
	}
	response = env.do(t, owner.Client, http.MethodDelete, "/api/projects/"+project.ID, nil)
	requireStatus(t, response, http.StatusNoContent)
	if _, err := os.Lstat(projectPath); !os.IsNotExist(err) {
		t.Fatalf("purged project directory remains: %v", err)
	}
	response = env.do(t, owner.Client, http.MethodGet, "/api/projects/"+project.ID, nil)
	requireStatus(t, response, http.StatusNotFound)
	var members int
	if err := env.app.db.QueryRow("SELECT COUNT(*) FROM project_members WHERE project_id = ?", project.ID).Scan(&members); err != nil || members != 0 {
		t.Fatal("purge did not remove project memberships")
	}
}

func TestPurgeNeverFollowsNestedOrProjectSymlinks(t *testing.T) {
	for _, rootLink := range []bool{false, true} {
		name := "nested symlink"
		if rootLink {
			name = "project root symlink"
		}
		t.Run(name, func(t *testing.T) {
			env := newTestEnv(t)
			owner := env.createAccount(t, "symlink@padstack.co.uk")
			project := env.createProject(t, owner, "Symlink containment")
			response := env.do(t, owner.Client, http.MethodPost, "/api/projects/"+project.ID+"/archive", nil)
			requireStatus(t, response, http.StatusOK)
			external := filepath.Join(env.dir, "external-must-survive")
			if err := os.Mkdir(external, 0o700); err != nil {
				t.Fatal(err)
			}
			marker := filepath.Join(external, "marker.txt")
			if err := os.WriteFile(marker, []byte("do not delete"), 0o600); err != nil {
				t.Fatal(err)
			}
			projectPath := filepath.Join(env.app.cfg.ProjectRoot, project.ID)
			if rootLink {
				if err := os.RemoveAll(projectPath); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(external, projectPath); err != nil {
					t.Fatal(err)
				}
			} else if err := os.Symlink(external, filepath.Join(projectPath, "Assets", "escape")); err != nil {
				t.Fatal(err)
			}
			past := time.Now().Add(-time.Hour).Unix()
			if _, err := env.app.db.Exec("UPDATE projects SET purge_after = ? WHERE id = ?", past, project.ID); err != nil {
				t.Fatal(err)
			}
			response = env.do(t, owner.Client, http.MethodPost, "/api/projects/"+project.ID+"/purge", nil)
			requireStatus(t, response, http.StatusNoContent)
			content, err := os.ReadFile(marker)
			if err != nil || string(content) != "do not delete" {
				t.Fatalf("purge followed a symlink: content=%q err=%v", content, err)
			}
			if _, err := os.Lstat(projectPath); !os.IsNotExist(err) {
				t.Fatalf("project path was not removed: %v", err)
			}
		})
	}
}

func TestFilesystemContainmentCollisionAndRollback(t *testing.T) {
	env := newTestEnv(t)
	for _, invalid := range []string{"../escape", "/absolute", "not-a-uuid", "AAAAAAAA-AAAA-AAAA-AAAA-AAAAAAAAAAAA", "00000000-0000-0000-0000-000000000000/.."} {
		if path, err := env.app.secureProjectPath(invalid); err == nil {
			t.Fatalf("unsafe project ID %q produced path %q", invalid, path)
		}
	}
	collision, _ := randomUUID()
	newID, _ := randomUUID()
	collisionPath := filepath.Join(env.app.cfg.ProjectRoot, collision)
	if err := os.Mkdir(collisionPath, 0o700); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(collisionPath, "preexisting")
	if err := os.WriteFile(marker, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	owner := env.createAccount(t, "collision@padstack.co.uk")
	calls := 0
	env.app.uuid = func() (string, error) {
		calls++
		if calls == 1 {
			return collision, nil
		}
		return newID, nil
	}
	project := env.createProject(t, owner, "Collision safe")
	if project.ID != newID {
		t.Fatalf("created project %s, wanted %s", project.ID, newID)
	}
	if content, err := os.ReadFile(marker); err != nil || string(content) != "keep" {
		t.Fatalf("pre-existing collision was modified: %q %v", content, err)
	}

	failedID, _ := randomUUID()
	env.app.uuid = func() (string, error) { return failedID, nil }
	missingOwner, _ := randomUUID()
	if _, err := env.app.createProject(context.Background(), missingOwner, "rollback", ""); err == nil {
		t.Fatal("creation with invalid owner unexpectedly succeeded")
	}
	if _, err := os.Lstat(filepath.Join(env.app.cfg.ProjectRoot, failedID)); !os.IsNotExist(err) {
		t.Fatalf("failed database insertion left files behind: %v", err)
	}
}

func TestProjectRootRejectsSymlink(t *testing.T) {
	dir := t.TempDir()
	real := filepath.Join(dir, "real")
	if err := os.Mkdir(real, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	if err := prepareProjectRoot(link); err == nil {
		t.Fatal("symlink project root was accepted")
	}
}

func assertProjectLayout(t *testing.T, root, id string) {
	t.Helper()
	projectPath := filepath.Join(root, id)
	info, err := os.Lstat(projectPath)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 || info.Mode().Perm() != 0o700 {
		t.Fatalf("unsafe project directory: info=%v err=%v", info, err)
	}
	for _, directory := range []string{"KiCad", "Model", "Assets"} {
		info, err := os.Lstat(filepath.Join(projectPath, directory))
		if err != nil || !info.IsDir() || info.Mode().Perm() != 0o700 {
			t.Fatalf("missing directory %s: %v", directory, err)
		}
	}
	if content, err := os.ReadFile(filepath.Join(projectPath, "README.md")); err != nil || len(content) == 0 {
		t.Fatalf("README missing: %v", err)
	}
	content, err := os.ReadFile(filepath.Join(projectPath, "KiCad", id+".kicad_pro"))
	if err != nil {
		t.Fatal(err)
	}
	var projectFile map[string]any
	if err := json.Unmarshal(content, &projectFile); err != nil || projectFile["meta"] == nil {
		t.Fatalf("invalid minimal KiCad project: %v", err)
	}
}
