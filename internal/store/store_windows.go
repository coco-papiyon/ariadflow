// Package store owns the local SQLite data and the Poller process lock.
package store

import (
	"context"
	"database/sql"
	_ "embed"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/coco-papiyon/ariadflow/internal/config"
	"golang.org/x/sys/windows"
	_ "modernc.org/sqlite"
)

//go:embed migrations/001_initial.sql
var initialSchema string

//go:embed migrations/002_monitor.sql
var monitorSchema string

//go:embed migrations/003_runner.sql
var runnerSchema string

//go:embed migrations/004_effects.sql
var effectsSchema string

//go:embed migrations/005_codex.sql
var codexSchema string

var migrations = []string{initialSchema, monitorSchema, runnerSchema, effectsSchema, codexSchema}

const applicationID = 0x41524941 // ARIA

type Store struct {
	db   *sql.DB
	lock windows.Handle
}

func Open(ctx context.Context, directory string) (*Store, error) {
	dir, err := filepath.Abs(directory)
	if err != nil {
		return nil, err
	}
	if strings.HasPrefix(dir, `\\`) {
		return nil, errors.New("data_dir must be on a local Windows drive")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create data directory: %w", err)
	}
	lock, err := lockFile(filepath.Join(dir, "poller.lock"))
	if err != nil {
		return nil, err
	}
	db, err := openDatabase(dir, "")
	if err != nil {
		return nil, errors.Join(err, unlockFile(lock))
	}
	s := &Store{db: db, lock: lock}
	if err := s.migrate(ctx); err != nil {
		return nil, errors.Join(fmt.Errorf("migrate SQLite: %w", err), s.Close())
	}
	var mode string
	if err := db.QueryRowContext(ctx, "PRAGMA journal_mode = WAL").Scan(&mode); err != nil {
		return nil, errors.Join(fmt.Errorf("enable SQLite WAL: %w", err), s.Close())
	}
	if mode != "wal" {
		return nil, errors.Join(fmt.Errorf("SQLite did not enable WAL; journal mode is %s", mode), s.Close())
	}
	return s, nil
}

func (s *Store) Close() error {
	if s.lock == 0 {
		return s.db.Close()
	}
	return errors.Join(s.db.Close(), unlockFile(s.lock))
}

func openDatabase(dir, mode string) (*sql.DB, error) {
	location := url.URL{Scheme: "file", Path: "/" + filepath.ToSlash(filepath.Join(dir, "poller.sqlite"))}
	params := url.Values{"_pragma": {"foreign_keys(ON)", "busy_timeout(5000)"}}
	if mode != "" {
		params.Set("mode", mode)
	}
	location.RawQuery = params.Encode()
	db, err := sql.Open("sqlite", location.String())
	if err == nil {
		db.SetMaxOpenConns(1)
	}
	return db, err
}

// OpenControl is for transactional queue commands while the Poller owns
// the OS lock. It never starts workers or alters the database schema.
func OpenControl(ctx context.Context, dir string) (*Store, error) {
	db, err := openDatabase(dir, "rw")
	if err != nil {
		return nil, err
	}
	var id, version int
	if err := db.QueryRowContext(ctx, "SELECT application_id, user_version FROM pragma_application_id, pragma_user_version").Scan(&id, &version); err != nil {
		return nil, errors.Join(err, db.Close())
	}
	if id != applicationID || version != len(migrations) {
		return nil, errors.Join(errors.New("initialize or upgrade the Poller database with run -once"), db.Close())
	}
	return &Store{db: db}, nil
}

func (s *Store) migrate(ctx context.Context) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	var version int
	if err := tx.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return err
	}
	if version < 0 || version > len(migrations) {
		return fmt.Errorf("unsupported schema version %d", version)
	}
	if err := identifyDatabase(ctx, tx, version); err != nil {
		return err
	}
	for _, migration := range migrations[version:] {
		if _, err := tx.ExecContext(ctx, migration); err != nil {
			return fmt.Errorf("schema version %d: %w", version+1, err)
		}
		version++
	}
	if _, err := tx.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", version)); err != nil {
		return err
	}
	return tx.Commit()
}

func identifyDatabase(ctx context.Context, tx *sql.Tx, version int) error {
	var id int
	if err := tx.QueryRowContext(ctx, "PRAGMA application_id").Scan(&id); err != nil {
		return err
	}
	switch id {
	case applicationID:
		return nil
	case 0:
	default:
		return errors.New("SQLite file belongs to a different application")
	}

	var count int
	// Before adding the application ID, schema version 1 had these tables.
	switch version {
	case 0:
		if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_schema WHERE name NOT GLOB 'sqlite_*'").
			Scan(&count); err != nil {
			return err
		}
		if count != 0 {
			return errors.New("SQLite file already contains an unrelated schema")
		}
	case 1:
		if err := tx.QueryRowContext(ctx, `
			SELECT count(*) FROM sqlite_schema
			WHERE type = 'table' AND name IN (
				'config_revisions', 'active_config', 'repositories', 'snapshots', 'fetch_cursors',
				'rule_baselines', 'rule_matches', 'launch_requests', 'runs', 'operations'
			)`).Scan(&count); err != nil {
			return err
		}
		if count != 10 {
			return errors.New("SQLite file does not contain the Ariadflow schema")
		}
	default:
		return errors.New("SQLite file has no Ariadflow application ID")
	}
	_, err := tx.ExecContext(ctx, fmt.Sprintf("PRAGMA application_id = %d", applicationID))
	return err
}

// Activate keeps both the previous configuration and associated state if any
// part of a replacement fails.
func (s *Store) Activate(ctx context.Context, path string, snapshot *config.Snapshot) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	for _, repo := range snapshot.Config.Repositories {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO repositories(id, github) VALUES (?, ?)
			ON CONFLICT(id) DO NOTHING`, repo.ID, repo.GitHub); err != nil {
			return err
		}
		var github string
		if err := tx.QueryRowContext(ctx, "SELECT github FROM repositories WHERE id = ?", repo.ID).Scan(&github); err != nil {
			return err
		}
		if !strings.EqualFold(github, repo.GitHub) {
			return fmt.Errorf("repository ID %s has saved state for a different GitHub repository", repo.ID)
		}
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO config_revisions(revision, yaml, recorded_at) VALUES (?, ?, ?)
		ON CONFLICT(revision) DO NOTHING`, snapshot.Revision, snapshot.YAML, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO active_config(singleton, source_path, revision) VALUES (1, ?, ?)
		ON CONFLICT(singleton) DO UPDATE SET
		    epoch = epoch + (source_path <> excluded.source_path OR revision <> excluded.revision),
		    source_path = excluded.source_path, revision = excluded.revision`,
		path, snapshot.Revision); err != nil {
		return err
	}
	if err := syncRules(ctx, tx, snapshot, time.Now()); err != nil {
		return err
	}
	return tx.Commit()
}

// Active reloads the last configuration validated for this file.
func (s *Store) Active(ctx context.Context, path string) (*config.Snapshot, error) {
	var filename, revision, data string
	err := s.db.QueryRowContext(ctx, `
		SELECT active_config.source_path, config_revisions.revision, config_revisions.yaml
		FROM active_config JOIN config_revisions USING (revision)
		WHERE singleton = 1`).Scan(&filename, &revision, &data)
	if err != nil {
		return nil, fmt.Errorf("recover active configuration: %w", err)
	}
	if !strings.EqualFold(path, filename) {
		return nil, errors.New("saved configuration belongs to a different YAML file")
	}
	snapshot, err := config.Parse(path, data)
	if err != nil {
		return nil, fmt.Errorf("validate stored active configuration: %w", err)
	}
	if snapshot.Revision != revision {
		return nil, errors.New("stored configuration revision does not match its contents")
	}
	return snapshot, nil
}
