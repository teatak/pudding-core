package sqlitestore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/teatak/pudding-core/internal/home"
)

// TODO(2027-02-18): remove the migration, the startup hook and its fixtures.
// Run after acquiring the daemon port but before queued inputs are recovered.
func (s *Store) MigrateSessionWorkspaces(dir string, now time.Time) error {
	if !now.Before(time.Date(2027, time.February, 18, 0, 0, 0, 0, time.FixedZone("SGT", 8*60*60))) {
		return nil
	}
	const marker = ".session-workspaces-migrated"
	data, err := home.OpenExistingArtifactRoot(dir, "data")
	if err != nil {
		return err
	}
	defer data.Close()
	if _, err := data.Lstat(marker); err == nil {
		return nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}

	// Include archived sessions, the assistant, and child sessions.
	rows, err := s.readDB.Query("SELECT id FROM sessions")
	if err != nil {
		return err
	}
	defer rows.Close()
	live := map[string]string{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return err
		}
		live[filepath.Base(home.SessionWorkspacePath(dir, id))] = id
	}
	if err := rows.Err(); err != nil {
		return err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	// Keep CLI-local settings at their original relative paths. Code files
	// never replace them, even when both old workspaces have the same name.
	for _, source := range []struct{ parent, folder, label string }{
		{"local-agents", "workspaces", "Agent"}, {"temp", ".code", "Code"},
	} {
		old, err := home.OpenExistingArtifactRoot(dir, source.parent, source.folder)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		defer old.Close()
		entries, err := fs.ReadDir(old.FS(), ".")
		if err != nil {
			return err
		}
		for _, entry := range entries {
			if !entry.IsDir() {
				continue
			}
			name := entry.Name()
			id, ok := live[name]
			if !ok {
				files, err := fs.ReadDir(old.FS(), name)
				if err != nil {
					return err
				}
				if len(files) == 0 {
					if err := old.Remove(name); err != nil {
						return err
					}
				}
				continue
			}
			from := filepath.Join(source.parent, source.folder, name)
			if err := s.moveSessionWorkspace(root, dir, id, from, source.label); err != nil {
				return fmt.Errorf("migrate %s: %w", from, err)
			}
		}
	}
	// A queued first CLI turn may not have created its cwd yet.
	if _, err := s.db.Exec(`UPDATE queued_inputs SET model_config=json_set(model_config,'$.localAgent.cwd',?2||session_id)
		WHERE json_valid(model_config) AND json_extract(model_config,'$.localAgent.cwd')=?1||session_id`,
		filepath.Join(dir, "local-agents", "workspaces")+string(filepath.Separator),
		filepath.Join(dir, "workspaces")+string(filepath.Separator)); err != nil {
		return err
	}
	f, err := data.OpenFile(marker, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	return f.Close()
}

func (s *Store) moveSessionWorkspace(root *os.Root, dir, id, from, label string) error {
	prepare := home.PrepareSessionWorkspace
	if label == "Code" {
		prepare = home.PrepareCodeScratch
	}
	target, err := prepare(dir, id)
	if err != nil {
		return err
	}
	dest := filepath.Join("workspaces", filepath.Base(target))
	children, err := fs.ReadDir(root.FS(), filepath.ToSlash(from))
	if err != nil {
		return err
	}
	// Keep a conflicting tree intact so relative links between its files keep working.
	var prefix string
	for _, entry := range children {
		if _, err := root.Lstat(filepath.Join(dest, entry.Name())); errors.Is(err, fs.ErrNotExist) {
			continue
		} else if err != nil {
			return err
		}
		prefix = "Recovered " + label
		for n := 2; ; n++ {
			if _, err := root.Lstat(filepath.Join(dest, prefix)); errors.Is(err, fs.ErrNotExist) {
				break
			} else if err != nil {
				return err
			}
			prefix = fmt.Sprintf("Recovered %s %d", label, n)
		}
		break
	}
	source := filepath.Join(dir, from)
	// Native CLI cwd values use the configured home. Directory approvals
	// and Code roots use canonical paths.
	realSource, err := filepath.EvalSymlinks(source)
	if err != nil {
		return err
	}
	realTarget, err := filepath.EvalSymlinks(target)
	if err != nil {
		return err
	}
	if label == "Code" {
		source = realSource
	}
	ctx := context.Background()
	grants, err := s.GetSessionDirectories(ctx, id)
	if err != nil {
		return err
	}
	// Preserve absolute links without modifying messages. Update database paths
	// only for this session and leave the old directory for retry on failure.
	if err := home.RecordWorkspaceMove(dir, id, source, prefix); err != nil {
		return err
	}
	if realSource != source {
		// An Agent may have printed its physical cwd rather than the configured path.
		if err := home.RecordWorkspaceMove(dir, id, realSource, prefix); err != nil {
			return err
		}
	}
	err = s.tx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		if err := relocateWorkspaceReferences(ctx, tx, id, source, target, prefix); err != nil {
			return err
		}
		// Keep each explicit grant at its original scope, even when a
		// conflicting tree moved into a recovery folder.
		changed := false
		for i, grant := range grants {
			rel, err := filepath.Rel(realSource, grant)
			if err != nil || !filepath.IsLocal(rel) {
				continue
			}
			grants[i] = filepath.Join(realTarget, prefix, rel)
			changed = true
			if rel != "." {
				if err := relocateWorkspaceFiles(ctx, tx, id, grant, grants[i], ""); err != nil {
					return err
				}
			}
		}
		if changed {
			if err := setSessionDirectoriesTx(ctx, tx, id, grants); err != nil {
				return err
			}
		}
		if prefix != "" {
			return root.Rename(from, filepath.Join(dest, prefix))
		}
		for _, entry := range children {
			if err := root.Rename(filepath.Join(from, entry.Name()), filepath.Join(dest, entry.Name())); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil || prefix != "" {
		return err
	}
	return root.Remove(from)
}

func relocateWorkspaceReferences(ctx context.Context, tx *sql.Tx, id, from, to, prefix string) error {
	for _, q := range []string{
		`UPDATE local_agent_sessions SET state=json_set(state,'$.cwd',?3) WHERE session_id=?1 AND json_extract(state,'$.cwd')=?2`,
		`UPDATE turns SET model_config=json_set(model_config,'$.localAgent.cwd',?3)
     WHERE session_id=?1 AND json_valid(model_config) AND json_extract(model_config,'$.localAgent.cwd')=?2`,
	} {
		if _, err := tx.ExecContext(ctx, q, id, from, to); err != nil {
			return err
		}
	}
	return relocateWorkspaceFiles(ctx, tx, id, from, to, prefix)
}

func relocateWorkspaceFiles(ctx context.Context, tx *sql.Tx, id, from, to, prefix string) error {
	if prefix != "" {
		prefix += "/"
	}
	if _, err := tx.ExecContext(ctx, `UPDATE turn_file_changes SET root_path=?3,path=?4||path,
    original_path=CASE WHEN original_path='' THEN '' ELSE ?4||original_path END
    WHERE session_id=?1 AND root_path=?2`, id, from, to, prefix); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `UPDATE library_recent_opens SET root_path=?3,path=?4||path WHERE source_session_id=?1 AND root_path=?2`, id, from, to, prefix)
	return err
}
