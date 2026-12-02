package poller

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/coco-papiyon/ariadflow/internal/config"
	"github.com/coco-papiyon/ariadflow/internal/store"
	"golang.org/x/sys/windows"
)

var ErrConfigConflict = errors.New("設定ファイルが更新されました。再読み込みしてから確認してください")

func (s *Session) DB() *store.Store   { return s.store }
func (s *Session) ConfigPath() string { return s.path }

func (s *Session) SaveConfig(base, body string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	next, err := config.Parse(s.path, body)
	if err != nil {
		return err
	}
	if !sameDirectory(s.current.Config.DataDir, next.Config.DataDir) {
		return errors.New("data_dir changed; restart the Poller to open the new directory")
	}
	target := s.path
	info, err := os.Lstat(target)
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		target, err = filepath.EvalSymlinks(target)
		if err != nil {
			return err
		}
	}
	temp, err := os.CreateTemp(filepath.Dir(target), ".ariadflow-*.yaml")
	if err != nil {
		return err
	}
	defer os.Remove(temp.Name())
	_, writeErr := io.WriteString(temp, body)
	if err := errors.Join(writeErr, temp.Sync(), temp.Close()); err != nil {
		return err
	}

	destination, err := windows.UTF16PtrFromString(target)
	if err != nil {
		return err
	}
	pending, err := windows.UTF16PtrFromString(temp.Name())
	if err != nil {
		return err
	}
	// Reject in-place writers while reading the revision to replace.
	handle, err := windows.CreateFile(destination, windows.GENERIC_READ,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_DELETE, nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if errors.Is(err, windows.ERROR_SHARING_VIOLATION) {
		return ErrConfigConflict
	}
	if err != nil {
		return fmt.Errorf("open current configuration for replacement: %w", err)
	}
	current := os.NewFile(uintptr(handle), target)
	old, statErr := current.Stat()
	data, readErr := io.ReadAll(current)
	if err := errors.Join(statErr, readErr, current.Close()); err != nil {
		return err
	}
	if fmt.Sprintf("%x", sha256.Sum256(data)) != base {
		return ErrConfigConflict
	}
	named, err := os.Stat(s.path)
	if err != nil || !os.SameFile(old, named) {
		return ErrConfigConflict
	}
	if next.Revision == base {
		return nil
	}
	if err := windows.MoveFileEx(pending, destination, windows.MOVEFILE_REPLACE_EXISTING|windows.MOVEFILE_WRITE_THROUGH); err != nil {
		return fmt.Errorf("replace configuration file: %w", err)
	}
	return nil
}
