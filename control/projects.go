package control

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"
)

// Project is returned only in the context of a project membership.
type Project struct {
	ID          string     `json:"id"`
	OwnerID     string     `json:"owner_id"`
	Name        string     `json:"name"`
	Description string     `json:"description"`
	Status      string     `json:"status"`
	Role        string     `json:"role"`
	Selected    bool       `json:"selected"`
	CreatedAt   time.Time  `json:"created_at"`
	UpdatedAt   time.Time  `json:"updated_at"`
	ArchivedAt  *time.Time `json:"archived_at,omitempty"`
	PurgeAfter  *time.Time `json:"purge_after,omitempty"`
}

type ProjectMember struct {
	UserID    string    `json:"user_id"`
	Email     string    `json:"email"`
	Status    string    `json:"status"`
	Role      string    `json:"role"`
	CreatedAt time.Time `json:"created_at"`
}

const projectQuery = `SELECT p.id, p.owner_id, p.name, p.description, p.status,
	p.created_at, p.updated_at, p.archived_at, p.purge_after, pm.role,
	CASE WHEN us.project_id IS NULL THEN 0 ELSE 1 END
	FROM projects p
	JOIN project_members pm ON pm.project_id = p.id AND pm.user_id = ?
	LEFT JOIN user_selections us ON us.project_id = p.id AND us.user_id = ?`

func prepareProjectRoot(root string) error {
	if !filepath.IsAbs(root) {
		return errors.New("project root must be absolute")
	}
	if err := os.MkdirAll(root, 0o700); err != nil {
		return fmt.Errorf("create project root: %w", err)
	}
	info, err := os.Lstat(root)
	if err != nil {
		return fmt.Errorf("inspect project root: %w", err)
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return errors.New("project root must be a real directory, not a symlink")
	}
	return nil
}

func (a *App) secureProjectPath(id string) (string, error) {
	if !validUUID(id) {
		return "", errors.New("invalid project UUID")
	}
	root := filepath.Clean(a.cfg.ProjectRoot)
	info, err := os.Lstat(root)
	if err != nil {
		return "", err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return "", errors.New("unsafe project root")
	}
	path := filepath.Join(root, id)
	relative, err := filepath.Rel(root, path)
	if err != nil || relative != id || strings.Contains(relative, string(os.PathSeparator)) {
		return "", errors.New("project path escapes root")
	}
	return path, nil
}

func validateProjectFields(name, description string) error {
	name = strings.TrimSpace(name)
	if !utf8.ValidString(name) || !utf8.ValidString(description) || strings.ContainsRune(name, '\x00') || strings.ContainsRune(description, '\x00') {
		return errors.New("invalid project text")
	}
	if utf8.RuneCountInString(name) < 1 || utf8.RuneCountInString(name) > 100 || utf8.RuneCountInString(description) > 2000 {
		return errors.New("project name must be 1-100 characters and description at most 2000")
	}
	return nil
}

func scanProject(scanner interface{ Scan(...any) error }) (Project, error) {
	var project Project
	var created, updated int64
	var archived, purge sql.NullInt64
	var selected int
	if err := scanner.Scan(&project.ID, &project.OwnerID, &project.Name, &project.Description,
		&project.Status, &created, &updated, &archived, &purge, &project.Role, &selected); err != nil {
		return Project{}, err
	}
	project.CreatedAt = time.Unix(created, 0).UTC()
	project.UpdatedAt = time.Unix(updated, 0).UTC()
	if archived.Valid {
		value := time.Unix(archived.Int64, 0).UTC()
		project.ArchivedAt = &value
	}
	if purge.Valid {
		value := time.Unix(purge.Int64, 0).UTC()
		project.PurgeAfter = &value
	}
	project.Selected = selected == 1
	return project, nil
}

func (a *App) projectForUser(ctx context.Context, id, userID string) (Project, error) {
	if !validUUID(id) {
		return Project{}, sql.ErrNoRows
	}
	return scanProject(a.db.QueryRowContext(ctx, projectQuery+" WHERE p.id = ?", userID, userID, id))
}

func (a *App) handleProjectList(w http.ResponseWriter, r *http.Request, user User) {
	rows, err := a.db.QueryContext(r.Context(), projectQuery+" ORDER BY p.created_at, p.id", user.ID, user.ID)
	if err != nil {
		a.internalError(w, "list projects", err)
		return
	}
	defer rows.Close()
	projects := make([]Project, 0)
	for rows.Next() {
		project, err := scanProject(rows)
		if err != nil {
			a.internalError(w, "scan projects", err)
			return
		}
		projects = append(projects, project)
	}
	if err := rows.Err(); err != nil {
		a.internalError(w, "list projects", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"projects": projects})
}

func (a *App) handleProjectCreate(w http.ResponseWriter, r *http.Request, user User) {
	var request struct {
		Name        string `json:"name"`
		Description string `json:"description"`
	}
	if !decodeJSON(w, r, &request) {
		return
	}
	request.Name = strings.TrimSpace(request.Name)
	if err := validateProjectFields(request.Name, request.Description); err != nil {
		writeError(w, http.StatusBadRequest, "invalid project")
		return
	}
	projectID, err := a.createProject(r.Context(), user.ID, request.Name, request.Description)
	if err != nil {
		a.internalError(w, "create project", err)
		return
	}
	project, err := a.projectForUser(r.Context(), projectID, user.ID)
	if err != nil {
		a.internalError(w, "load created project", err)
		return
	}
	writeJSON(w, http.StatusCreated, project)
}

type projectFilesystem struct {
	id   string
	path string
}

func (a *App) createProjectFilesystem() (projectFilesystem, error) {
	for attempts := 0; attempts < 8; attempts++ {
		id, err := a.newID()
		if err != nil {
			return projectFilesystem{}, err
		}
		path, err := a.secureProjectPath(id)
		if err != nil {
			return projectFilesystem{}, err
		}
		if err := os.Mkdir(path, 0o700); err != nil {
			if os.IsExist(err) {
				// A collision is never removed or opened: it was not created by us.
				continue
			}
			return projectFilesystem{}, err
		}
		created := projectFilesystem{id: id, path: path}
		keep := false
		defer func() {
			if !keep {
				_ = os.RemoveAll(path)
			}
		}()
		for _, directory := range []string{"KiCad", "Model", "Assets"} {
			if err := os.Mkdir(filepath.Join(path, directory), 0o700); err != nil {
				return projectFilesystem{}, err
			}
		}
		readme := []byte("# PadStack project\n\nPrivate project data. Directory layout:\n\n- `KiCad/`: KiCad design files\n- `Model/`: generated and source models\n- `Assets/`: project assets\n")
		if err := writeNewFile(filepath.Join(path, "README.md"), readme); err != nil {
			return projectFilesystem{}, err
		}
		projectFile := map[string]any{
			"board":  map[string]any{},
			"meta":   map[string]any{"filename": id + ".kicad_pro", "version": 1},
			"sheets": []any{},
		}
		encoded, err := json.MarshalIndent(projectFile, "", "  ")
		if err != nil {
			return projectFilesystem{}, err
		}
		encoded = append(encoded, '\n')
		if err := writeNewFile(filepath.Join(path, "KiCad", id+".kicad_pro"), encoded); err != nil {
			return projectFilesystem{}, err
		}
		keep = true
		return created, nil
	}
	return projectFilesystem{}, errors.New("could not allocate a unique project directory")
}

func writeNewFile(path string, content []byte) (returnErr error) {
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	defer func() {
		if err := file.Close(); returnErr == nil {
			returnErr = err
		}
	}()
	_, err = file.Write(content)
	return err
}

func (a *App) createProject(ctx context.Context, ownerID, name, description string) (projectID string, returnErr error) {
	created, err := a.createProjectFilesystem()
	if err != nil {
		return "", err
	}
	committed := false
	defer func() {
		if !committed {
			// This path was newly created by createProjectFilesystem. Existing
			// collision paths are never included in cleanup.
			_ = os.RemoveAll(created.path)
		}
	}()
	tx, err := a.db.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	now := a.now().Unix()
	if _, err := tx.ExecContext(ctx, `INSERT INTO projects
		(id, owner_id, name, description, status, created_at, updated_at)
		VALUES (?, ?, ?, ?, 'active', ?, ?)`, created.id, ownerID, name, description, now, now); err != nil {
		return "", err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO project_members(project_id, user_id, role, created_at)
		VALUES (?, ?, 'owner', ?)`, created.id, ownerID, now); err != nil {
		return "", err
	}
	if err := tx.Commit(); err != nil {
		return "", err
	}
	committed = true
	return created.id, nil
}

func (a *App) handleProjectGet(w http.ResponseWriter, r *http.Request, user User) {
	project, err := a.projectForUser(r.Context(), r.PathValue("id"), user.ID)
	if errors.Is(err, sql.ErrNoRows) {
		writeError(w, http.StatusNotFound, "project not found")
		return
	}
	if err != nil {
		a.internalError(w, "get project", err)
		return
	}
	writeJSON(w, http.StatusOK, project)
}

func (a *App) handleProjectPatch(w http.ResponseWriter, r *http.Request, user User) {
	project, ok := a.projectAccess(w, r, user, false)
	if !ok || !requireActiveProject(w, project) {
		return
	}
	var request struct {
		Name        *string `json:"name"`
		Description *string `json:"description"`
	}
	if !decodeJSON(w, r, &request) {
		return
	}
	if request.Name == nil && request.Description == nil {
		writeError(w, http.StatusBadRequest, "name or description is required")
		return
	}
	name, description := project.Name, project.Description
	if request.Name != nil {
		name = strings.TrimSpace(*request.Name)
	}
	if request.Description != nil {
		description = *request.Description
	}
	if err := validateProjectFields(name, description); err != nil {
		writeError(w, http.StatusBadRequest, "invalid project")
		return
	}
	result, err := a.db.ExecContext(r.Context(), `UPDATE projects SET name = ?, description = ?, updated_at = ?
		WHERE id = ? AND status = 'active'`, name, description, a.now().Unix(), project.ID)
	if err != nil {
		a.internalError(w, "patch project", err)
		return
	}
	if count, _ := result.RowsAffected(); count != 1 {
		writeError(w, http.StatusConflict, "project state changed during update")
		return
	}
	updated, err := a.projectForUser(r.Context(), project.ID, user.ID)
	if err != nil {
		a.internalError(w, "load patched project", err)
		return
	}
	writeJSON(w, http.StatusOK, updated)
}

func (a *App) projectAccess(w http.ResponseWriter, r *http.Request, user User, ownerOnly bool) (Project, bool) {
	project, err := a.projectForUser(r.Context(), r.PathValue("id"), user.ID)
	if errors.Is(err, sql.ErrNoRows) {
		writeError(w, http.StatusNotFound, "project not found")
		return Project{}, false
	}
	if err != nil {
		a.internalError(w, "project access", err)
		return Project{}, false
	}
	if ownerOnly && project.Role != "owner" {
		writeError(w, http.StatusForbidden, "project owner required")
		return Project{}, false
	}
	return project, true
}

func requireActiveProject(w http.ResponseWriter, project Project) bool {
	if project.Status != "active" {
		writeError(w, http.StatusConflict, "archived project is read-only")
		return false
	}
	return true
}

func (a *App) handleProjectArchive(w http.ResponseWriter, r *http.Request, user User) {
	project, ok := a.projectAccess(w, r, user, true)
	if !ok {
		return
	}
	if project.Status == "active" {
		if err := a.stopProjectWorkers(r.Context(), project.ID); err != nil {
			a.internalError(w, "stop archived project workers", err)
			return
		}
		if err := a.stopSysON(r.Context(), project.ID); err != nil {
			a.internalError(w, "stop archived SysON runtime", err)
			return
		}
		tx, err := a.db.BeginTx(r.Context(), nil)
		if err != nil {
			a.internalError(w, "archive project", err)
			return
		}
		defer tx.Rollback()
		now := a.now()
		if _, err := tx.ExecContext(r.Context(), `UPDATE projects SET status = 'archived', archived_at = ?,
			purge_after = ?, updated_at = ? WHERE id = ? AND status = 'active'`,
			now.Unix(), now.Add(archiveRetention).Unix(), now.Unix(), project.ID); err != nil {
			a.internalError(w, "archive project", err)
			return
		}
		if _, err := tx.ExecContext(r.Context(), "DELETE FROM user_selections WHERE project_id = ?", project.ID); err != nil {
			a.internalError(w, "clear archived project selections", err)
			return
		}
		if err := tx.Commit(); err != nil {
			a.internalError(w, "commit project archive", err)
			return
		}
	}
	archived, err := a.projectForUser(r.Context(), project.ID, user.ID)
	if err != nil {
		a.internalError(w, "load archived project", err)
		return
	}
	writeJSON(w, http.StatusOK, archived)
}

func (a *App) handleProjectRestore(w http.ResponseWriter, r *http.Request, user User) {
	project, ok := a.projectAccess(w, r, user, true)
	if !ok {
		return
	}
	if project.Status == "archived" {
		if _, err := a.db.ExecContext(r.Context(), `UPDATE projects SET status = 'active', archived_at = NULL,
			purge_after = NULL, updated_at = ? WHERE id = ? AND status = 'archived'`, a.now().Unix(), project.ID); err != nil {
			a.internalError(w, "restore project", err)
			return
		}
	}
	restored, err := a.projectForUser(r.Context(), project.ID, user.ID)
	if err != nil {
		a.internalError(w, "load restored project", err)
		return
	}
	writeJSON(w, http.StatusOK, restored)
}

func (a *App) handleProjectPurge(w http.ResponseWriter, r *http.Request, user User) {
	project, ok := a.projectAccess(w, r, user, true)
	if !ok {
		return
	}
	if project.Status != "archived" {
		writeError(w, http.StatusConflict, "project must be archived before purge")
		return
	}
	if project.PurgeAfter == nil || a.now().Before(*project.PurgeAfter) {
		writeError(w, http.StatusConflict, "project is still within its 7-day retention period")
		return
	}
	tx, err := a.db.BeginTx(r.Context(), nil)
	if err != nil {
		a.internalError(w, "begin project purge", err)
		return
	}
	defer tx.Rollback()
	// Recheck retention and ownership in the transaction and keep it open while
	// unlinking files. With the single SQLite connection this prevents a
	// concurrent restore from making an already-purged directory active again.
	var status string
	var purgeAfter int64
	if err := tx.QueryRowContext(r.Context(), "SELECT status, purge_after FROM projects WHERE id = ? AND owner_id = ?", project.ID, user.ID).Scan(&status, &purgeAfter); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusNotFound, "project not found")
		} else {
			a.internalError(w, "recheck project purge", err)
		}
		return
	}
	if status != "archived" || a.now().Before(time.Unix(purgeAfter, 0)) {
		writeError(w, http.StatusConflict, "project state or retention changed during purge")
		return
	}
	path, err := a.secureProjectPath(project.ID)
	if err != nil {
		a.internalError(w, "locate project for purge", err)
		return
	}
	if err := a.purgeSysON(r.Context(), project.ID); err != nil {
		a.internalError(w, "purge isolated SysON runtime", err)
		return
	}
	if err := removeProjectTree(path); err != nil {
		a.internalError(w, "purge project files", err)
		return
	}
	result, err := tx.ExecContext(r.Context(), "DELETE FROM projects WHERE id = ? AND owner_id = ? AND status = 'archived'", project.ID, user.ID)
	if err != nil {
		a.internalError(w, "purge project metadata", err)
		return
	}
	if count, _ := result.RowsAffected(); count != 1 {
		writeError(w, http.StatusConflict, "project state changed during purge")
		return
	}
	if err := tx.Commit(); err != nil {
		a.internalError(w, "commit project purge", err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func removeProjectTree(path string) error {
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		// Remove only the link, never the linked project or external directory.
		return os.Remove(path)
	}
	if !info.IsDir() {
		return errors.New("project path is not a directory")
	}
	// os.RemoveAll uses Lstat/unlink semantics and does not traverse symlinks.
	return os.RemoveAll(path)
}

func (a *App) handleProjectSelect(w http.ResponseWriter, r *http.Request, user User) {
	project, ok := a.projectAccess(w, r, user, false)
	if !ok || !requireActiveProject(w, project) {
		return
	}
	if err := a.prepareWorkspace(r.Context(), user.ID, project.ID); err != nil {
		a.internalError(w, "prepare application workspace", err)
		return
	}
	result, err := a.db.ExecContext(r.Context(), `INSERT INTO user_selections(user_id, project_id, selected_at)
		SELECT ?, ?, ? WHERE EXISTS (
			SELECT 1 FROM project_members pm JOIN projects p ON p.id = pm.project_id
			WHERE pm.user_id = ? AND pm.project_id = ? AND p.status = 'active'
		) ON CONFLICT(user_id) DO UPDATE SET project_id = excluded.project_id,
		selected_at = excluded.selected_at`, user.ID, project.ID, a.now().Unix(), user.ID, project.ID)
	if err != nil {
		a.internalError(w, "select project", err)
		return
	}
	if count, _ := result.RowsAffected(); count != 1 {
		writeError(w, http.StatusConflict, "project cannot be selected in its current state")
		return
	}
	project.Selected = true
	writeJSON(w, http.StatusOK, project)
}

func (a *App) handleMemberList(w http.ResponseWriter, r *http.Request, user User) {
	project, ok := a.projectAccess(w, r, user, false)
	if !ok {
		return
	}
	rows, err := a.db.QueryContext(r.Context(), `SELECT u.id, u.email, u.status, pm.role, pm.created_at
		FROM project_members pm JOIN users u ON u.id = pm.user_id
		WHERE pm.project_id = ? ORDER BY pm.created_at, u.email`, project.ID)
	if err != nil {
		a.internalError(w, "list project members", err)
		return
	}
	defer rows.Close()
	members := make([]ProjectMember, 0)
	for rows.Next() {
		var member ProjectMember
		var created int64
		if err := rows.Scan(&member.UserID, &member.Email, &member.Status, &member.Role, &created); err != nil {
			a.internalError(w, "scan project members", err)
			return
		}
		member.CreatedAt = time.Unix(created, 0).UTC()
		members = append(members, member)
	}
	if err := rows.Err(); err != nil {
		a.internalError(w, "list project members", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"members": members})
}

func (a *App) handleMemberAdd(w http.ResponseWriter, r *http.Request, user User) {
	project, ok := a.projectAccess(w, r, user, true)
	if !ok || !requireActiveProject(w, project) {
		return
	}
	var request struct {
		UserID string `json:"user_id"`
		Email  string `json:"email"`
		Role   string `json:"role"`
	}
	if !decodeJSON(w, r, &request) {
		return
	}
	if request.Role != "editor" || (request.UserID == "" && request.Email == "") || (request.UserID != "" && request.Email != "") {
		writeError(w, http.StatusBadRequest, "an active user ID or email and editor role are required")
		return
	}
	var target ProjectMember
	var err error
	if request.Email != "" {
		email, normalizeErr := normalizeEmail(request.Email)
		if normalizeErr != nil {
			writeError(w, http.StatusBadRequest, "invalid member email")
			return
		}
		err = a.db.QueryRowContext(r.Context(), "SELECT id, email, status FROM users WHERE email = ?", email).Scan(&target.UserID, &target.Email, &target.Status)
		request.UserID = target.UserID
	} else {
		if !validUUID(request.UserID) {
			writeError(w, http.StatusBadRequest, "invalid member user ID")
			return
		}
		err = a.db.QueryRowContext(r.Context(), "SELECT id, email, status FROM users WHERE id = ?", request.UserID).Scan(&target.UserID, &target.Email, &target.Status)
	}
	if errors.Is(err, sql.ErrNoRows) {
		writeError(w, http.StatusNotFound, "user not found")
		return
	}
	if err != nil {
		a.internalError(w, "load new project member", err)
		return
	}
	if target.Status != "active" {
		writeError(w, http.StatusConflict, "only existing active users can be added")
		return
	}
	var existingRole string
	err = a.db.QueryRowContext(r.Context(), "SELECT role FROM project_members WHERE project_id = ? AND user_id = ?", project.ID, request.UserID).Scan(&existingRole)
	if err == nil {
		if existingRole == "owner" {
			writeError(w, http.StatusConflict, "project owner membership cannot be changed")
			return
		}
		writeJSON(w, http.StatusOK, ProjectMember{UserID: target.UserID, Email: target.Email, Status: target.Status, Role: existingRole})
		return
	}
	if !errors.Is(err, sql.ErrNoRows) {
		a.internalError(w, "check project membership", err)
		return
	}
	now := a.now().Unix()
	result, err := a.db.ExecContext(r.Context(), `INSERT INTO project_members(project_id, user_id, role, created_at)
		SELECT ?, ?, 'editor', ? FROM users target
		WHERE target.id = ? AND target.status = 'active'
		AND EXISTS (SELECT 1 FROM projects WHERE id = ? AND owner_id = ? AND status = 'active')`,
		project.ID, request.UserID, now, request.UserID, project.ID, user.ID)
	if err != nil {
		a.internalError(w, "add project member", err)
		return
	}
	if count, _ := result.RowsAffected(); count != 1 {
		writeError(w, http.StatusConflict, "project or member state changed during update")
		return
	}
	target.Role = "editor"
	target.CreatedAt = time.Unix(now, 0).UTC()
	writeJSON(w, http.StatusCreated, target)
}

func (a *App) handleMemberPatch(w http.ResponseWriter, r *http.Request, user User) {
	project, ok := a.projectAccess(w, r, user, true)
	if !ok || !requireActiveProject(w, project) {
		return
	}
	var request struct {
		Role string `json:"role"`
	}
	if !decodeJSON(w, r, &request) {
		return
	}
	targetID := r.PathValue("userID")
	if !validUUID(targetID) || request.Role != "editor" {
		writeError(w, http.StatusBadRequest, "only the editor role can be assigned")
		return
	}
	var status string
	if err := a.db.QueryRowContext(r.Context(), "SELECT status FROM users WHERE id = ?", targetID).Scan(&status); err != nil || status != "active" {
		writeError(w, http.StatusConflict, "member must be an existing active user")
		return
	}
	var role string
	err := a.db.QueryRowContext(r.Context(), "SELECT role FROM project_members WHERE project_id = ? AND user_id = ?", project.ID, targetID).Scan(&role)
	if errors.Is(err, sql.ErrNoRows) {
		writeError(w, http.StatusNotFound, "project member not found")
		return
	}
	if err != nil {
		a.internalError(w, "load project member", err)
		return
	}
	if role == "owner" {
		writeError(w, http.StatusConflict, "project owner membership cannot be changed")
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"user_id": targetID, "role": "editor"})
}

func (a *App) handleMemberDelete(w http.ResponseWriter, r *http.Request, user User) {
	project, ok := a.projectAccess(w, r, user, true)
	if !ok || !requireActiveProject(w, project) {
		return
	}
	targetID := r.PathValue("userID")
	if !validUUID(targetID) {
		writeError(w, http.StatusNotFound, "project member not found")
		return
	}
	tx, err := a.db.BeginTx(r.Context(), nil)
	if err != nil {
		a.internalError(w, "remove project member", err)
		return
	}
	defer tx.Rollback()
	var role string
	err = tx.QueryRowContext(r.Context(), "SELECT role FROM project_members WHERE project_id = ? AND user_id = ?", project.ID, targetID).Scan(&role)
	if errors.Is(err, sql.ErrNoRows) {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if err != nil {
		a.internalError(w, "load project member for removal", err)
		return
	}
	if role == "owner" {
		writeError(w, http.StatusConflict, "project owner cannot be removed")
		return
	}
	var selected int
	if err := tx.QueryRowContext(r.Context(), "SELECT COUNT(*) FROM user_selections WHERE project_id = ? AND user_id = ?", project.ID, targetID).Scan(&selected); err != nil {
		a.internalError(w, "check removed member selection", err)
		return
	}
	if selected == 1 {
		if err := a.stopPi(r.Context(), targetID); err != nil {
			a.internalError(w, "stop removed member worker", err)
			return
		}
	}
	result, err := tx.ExecContext(r.Context(), `DELETE FROM project_members
		WHERE project_id = ? AND user_id = ? AND role = 'editor'
		AND EXISTS (SELECT 1 FROM projects WHERE id = ? AND owner_id = ? AND status = 'active')`,
		project.ID, targetID, project.ID, user.ID)
	if err != nil {
		a.internalError(w, "remove project member", err)
		return
	}
	if count, _ := result.RowsAffected(); count != 1 {
		writeError(w, http.StatusConflict, "project state changed during member removal")
		return
	}
	if _, err := tx.ExecContext(r.Context(), "DELETE FROM user_selections WHERE project_id = ? AND user_id = ?", project.ID, targetID); err != nil {
		a.internalError(w, "clear removed member selection", err)
		return
	}
	if err := tx.Commit(); err != nil {
		a.internalError(w, "commit member removal", err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
