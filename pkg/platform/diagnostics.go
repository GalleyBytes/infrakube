package platform

import (
	"context"
	"errors"
	"os"
	"path/filepath"
)

func (s *Store) ExportDiagnostics(ctx context.Context, runID, directory string) error {
	var owner bool
	if err := s.db.QueryRowContext(ctx, `SELECT pg_get_userbyid(c.relowner)=session_user
FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace
WHERE n.nspname=current_schema() AND n.nspname NOT LIKE 'pg_%'
AND c.relname='platform_artifacts' AND c.relrowsecurity`).Scan(&owner); err != nil {
		return err
	}
	if !owner {
		return errors.New("restricted diagnostics require the metadata-owner database identity and artifact key")
	}
	run, err := s.Run(ctx, runID)
	if err != nil {
		return err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT kind,content FROM platform_artifacts
WHERE run_id=$1 AND kind LIKE 'diagnostic-%' ORDER BY kind LIMIT 16`, runID)
	if err != nil {
		return err
	}
	files := map[string][]byte{}
	for rows.Next() {
		var kind string
		var encrypted []byte
		if err := rows.Scan(&kind, &encrypted); err != nil {
			rows.Close()
			return err
		}
		if !safeName.MatchString(kind) {
			rows.Close()
			return errors.New("invalid diagnostic artifact name")
		}
		body, err := s.decrypt(runID, kind, encrypted)
		if err != nil {
			rows.Close()
			return err
		}
		files[kind+".txt"] = body
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	if len(files) == 0 {
		return errors.New("run has no restricted diagnostic artifacts")
	}
	if !filepath.IsAbs(directory) {
		return errors.New("diagnostics require an absolute private output directory")
	}
	if err := os.Mkdir(directory, 0700); err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := appendAudit(ctx, tx, Audit{Actor: "metadata-owner", Action: "diagnostics.export-requested",
		StackID: run.StackID, RunID: run.ID, Detail: "restricted provider output exported to a private local directory"}); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	for name, body := range files {
		file, err := os.OpenFile(filepath.Join(directory, name), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err != nil {
			return err
		}
		_, writeErr := file.Write(body)
		closeErr := file.Close()
		if err := errors.Join(writeErr, closeErr); err != nil {
			return err
		}
	}
	return nil
}
