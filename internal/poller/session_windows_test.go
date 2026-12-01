package poller

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/coco-papiyon/ariadflow/internal/store"
)

func TestReloadAndRecoverLastValidConfiguration(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	settings := filepath.Join(root, "poller.yaml")
	write := func(text string) {
		t.Helper()
		if err := os.WriteFile(settings, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("version: 1\npoll_interval: 5m\n")
	s, err := Open(ctx, settings, "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if s != nil {
			_ = s.Close()
		}
	})
	if other, err := Open(ctx, settings, ""); !errors.Is(err, store.ErrDataDirInUse) {
		if other != nil {
			_ = other.Close()
		}
		t.Fatalf("second Poller: %v", err)
	}
	before := s.Current().Revision
	write("version: 2\n")
	if changed, err := s.Reload(ctx); err == nil || changed || s.Current().Revision != before {
		t.Fatalf("invalid configuration replaced the current revision: changed=%v err=%v", changed, err)
	}
	write("version: 1\ndata_dir: elsewhere\n")
	if changed, err := s.Reload(ctx); err == nil || changed || !strings.Contains(err.Error(), "data_dir changed") {
		t.Fatalf("moving storage during reload: changed=%v err=%v", changed, err)
	}
	write("version: 1\npoll_interval: 3m\n")
	if changed, err := s.Reload(ctx); err != nil || !changed || s.Current().Revision == before {
		t.Fatalf("valid configuration did not replace the current revision: changed=%v err=%v", changed, err)
	}
	latest := s.Current().Revision
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = nil
	write("version: [bad\n")
	s, err = Open(ctx, settings, filepath.Join(root, "data"))
	if err != nil {
		t.Fatal(err)
	}
	if s.StartupWarning == nil || s.Current().Revision != latest {
		t.Fatalf("did not recover latest valid configuration: %+v", s.Current())
	}
}
