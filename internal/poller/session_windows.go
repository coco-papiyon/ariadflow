// Package poller loads the current runtime configuration and owns the store.
package poller

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/coco-papiyon/ariadflow/internal/config"
	"github.com/coco-papiyon/ariadflow/internal/store"
)

type Session struct {
	mu      sync.Mutex
	path    string
	store   *store.Store
	current *config.Snapshot

	// StartupWarning is set when the configuration was recovered from SQLite.
	StartupWarning error
}

func Open(ctx context.Context, filename, recoveryDir string) (*Session, error) {
	path, err := filepath.Abs(filename)
	if err != nil {
		return nil, err
	}
	snapshot, loadErr := config.Load(path)
	var directory string
	if loadErr == nil {
		directory = snapshot.Config.DataDir
	} else {
		if recoveryDir == "" {
			return nil, fmt.Errorf("configuration cannot be loaded; supply -recovery-data-dir to recover a saved version: %w", loadErr)
		}
		directory, err = filepath.Abs(recoveryDir)
		if err != nil {
			return nil, err
		}
		if _, err := os.Stat(filepath.Join(directory, "poller.sqlite")); err != nil {
			return nil, fmt.Errorf("locate existing recovery database: %w", err)
		}
	}
	s, err := store.Open(ctx, directory)
	if err != nil {
		return nil, err
	}
	if loadErr == nil {
		loadErr = s.Activate(ctx, path, snapshot)
	}
	if loadErr != nil {
		snapshot, err = s.Active(ctx, path)
		if err == nil && !sameDirectory(directory, snapshot.Config.DataDir) {
			err = errors.New("recovery database directory does not match the saved configuration")
		}
		if err == nil {
			err = s.Activate(ctx, path, snapshot)
		}
		if err != nil {
			return nil, errors.Join(loadErr, err, s.Close())
		}
	}
	return &Session{path: path, store: s, current: snapshot, StartupWarning: loadErr}, nil
}

func (s *Session) Close() error {
	return s.store.Close()
}

// Current returns the current read-only snapshot, even after an invalid reload.
func (s *Session) Current() *config.Snapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.current
}

func (s *Session) Reload(ctx context.Context) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	next, err := config.Load(s.path)
	if err != nil {
		return false, err
	}
	if !sameDirectory(s.current.Config.DataDir, next.Config.DataDir) {
		return false, errors.New("data_dir changed; restart the Poller to open the new directory")
	}
	if next.Revision == s.current.Revision {
		return false, nil
	}
	if err := s.store.Activate(ctx, s.path, next); err != nil {
		return false, err
	}
	s.current = next
	return true, nil
}

func sameDirectory(a, b string) bool {
	if strings.EqualFold(a, b) {
		return true
	}
	aInfo, aErr := os.Stat(a)
	bInfo, bErr := os.Stat(b)
	return aErr == nil && bErr == nil && os.SameFile(aInfo, bInfo)
}
