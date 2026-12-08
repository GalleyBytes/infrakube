package platform

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

const backupLimit = 64 << 20
const backupMagic = "IKSTATE1"

func (s *Store) BackupStackState(ctx context.Context, writer io.Writer, stackID string, cfg ExecutionConfig, key []byte) error {
	stack, err := s.Stack(ctx, stackID)
	if err != nil {
		return err
	}
	if err := cfg.ValidateStack(stack); err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, query := range []struct {
		sql  string
		args []any
	}{
		{sql: "SELECT pg_try_advisory_xact_lock_shared(76103422)"},
		{sql: "SELECT pg_try_advisory_xact_lock(hashtextextended($1, 1))", args: []any{stackID}},
	} {
		var locked bool
		if err := tx.QueryRowContext(ctx, query.sql, query.args...).Scan(&locked); err != nil {
			return err
		}
		if !locked {
			return errors.New("scheduler or state writer is busy; backup requires quiescence")
		}
	}
	var active bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM platform_runs WHERE stack_id=$1
AND document->>'status' IN ('Planning','Applying','Reconciling','Blocked'))`, stackID).Scan(&active); err != nil {
		return err
	}
	if active {
		return errors.New("state backup refuses an active or unresolved writer")
	}
	var archive bytes.Buffer
	if err := BackupState(&archive, filepath.Join(cfg.DataDirectory, "stacks", stackID), key); err != nil {
		return err
	}
	if err := appendAudit(ctx, tx, Audit{Actor: "namespace-worker", Action: "state.backup",
		StackID: stackID, Digest: digest(archive.Bytes()), Detail: "encrypted local-state checkpoint"}); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	_, err = writer.Write(archive.Bytes())
	return err
}

func backupCipher(key []byte) (cipher.AEAD, error) {
	if len(key) != 32 {
		return nil, errors.New("backup encryption requires a 32-byte key")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

func BackupState(writer io.Writer, directory string, key []byte) error {
	aead, err := backupCipher(key)
	if err != nil {
		return err
	}
	var compressed bytes.Buffer
	zip := gzip.NewWriter(&compressed)
	archive := tar.NewWriter(zip)
	var total int64
	err = filepath.WalkDir(directory, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			if entry.Name() == ".terraform" {
				return filepath.SkipDir
			}
			return nil
		}
		if entry.Type()&os.ModeSymlink != 0 || !entry.Type().IsRegular() {
			return errors.New("state backups do not follow symlinks or special files")
		}
		if !strings.HasSuffix(entry.Name(), ".tfstate") && !strings.HasSuffix(entry.Name(), ".tfstate.backup") {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		total += info.Size()
		if total > backupLimit {
			return errors.New("local state backup exceeds 64 MiB limit; use a remote backend")
		}
		relative, err := filepath.Rel(directory, path)
		if err != nil {
			return err
		}
		header := &tar.Header{Name: filepath.ToSlash(relative), Mode: 0600, Size: info.Size(), Typeflag: tar.TypeReg}
		if err := archive.WriteHeader(header); err != nil {
			return err
		}
		file, err := os.Open(path)
		if err != nil {
			return err
		}
		_, err = io.CopyN(archive, file, info.Size())
		file.Close()
		return err
	})
	if err != nil {
		return err
	}
	if err := archive.Close(); err != nil {
		return err
	}
	if err := zip.Close(); err != nil {
		return err
	}
	nonce := make([]byte, aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return err
	}
	sealed := aead.Seal(nonce, nonce, compressed.Bytes(), []byte(backupMagic))
	if _, err := io.WriteString(writer, backupMagic); err != nil {
		return err
	}
	_, err = writer.Write(sealed)
	return err
}

func RestoreState(reader io.Reader, directory string, key []byte) error {
	aead, err := backupCipher(key)
	if err != nil {
		return err
	}
	body, err := io.ReadAll(io.LimitReader(reader, backupLimit+1))
	if err != nil {
		return err
	}
	n := len(backupMagic)
	if len(body) > backupLimit || len(body) < n+aead.NonceSize() || string(body[:n]) != backupMagic {
		return errors.New("invalid or oversized state backup")
	}
	body = body[n:]
	compressed, err := aead.Open(nil, body[:aead.NonceSize()], body[aead.NonceSize():], []byte(backupMagic))
	if err != nil {
		return errors.New("state backup authentication failed")
	}
	entries, err := os.ReadDir(directory)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if len(entries) != 0 {
		return errors.New("restore destination must be empty; never overwrite active state")
	}
	zip, err := gzip.NewReader(bytes.NewReader(compressed))
	if err != nil {
		return err
	}
	defer zip.Close()
	archive := tar.NewReader(io.LimitReader(zip, backupLimit+1))
	type file struct {
		name string
		body []byte
	}
	var files []file
	var total int64
	// Validate the complete archive before creating any restored state.
	for {
		header, err := archive.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		name := filepath.Clean(filepath.FromSlash(header.Name))
		if header.Typeflag != tar.TypeReg || filepath.IsAbs(name) || name == "." || name == ".." ||
			strings.HasPrefix(name, ".."+string(filepath.Separator)) ||
			(!strings.HasSuffix(name, ".tfstate") && !strings.HasSuffix(name, ".tfstate.backup")) {
			return errors.New("unsafe path or file type in state backup")
		}
		total += header.Size
		if header.Size < 0 || total > backupLimit {
			return errors.New("decompressed state backup exceeds limit")
		}
		body, err := io.ReadAll(archive)
		if err != nil || int64(len(body)) != header.Size {
			return errors.New("truncated state backup")
		}
		files = append(files, file{name: name, body: body})
	}
	if err := os.MkdirAll(directory, 0700); err != nil {
		return err
	}
	for _, file := range files {
		path := filepath.Join(directory, file.name)
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			return err
		}
		if err := os.WriteFile(path, file.body, 0600); err != nil {
			return err
		}
	}
	return nil
}
