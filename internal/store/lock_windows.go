package store

import (
	"errors"
	"fmt"

	"golang.org/x/sys/windows"
)

var ErrDataDirInUse = errors.New("another Poller owns the data directory")

// The handle disallows deletion of the lock file while it is open. Windows
// releases the byte-range lock when the process exits, including after a crash.
func lockFile(path string) (windows.Handle, error) {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return 0, err
	}
	handle, err := windows.CreateFile(name, windows.GENERIC_READ|windows.GENERIC_WRITE,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil, windows.OPEN_ALWAYS,
		windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		return 0, fmt.Errorf("open data-directory lock: %w", err)
	}
	if err := windows.LockFileEx(handle, windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY,
		0, 1, 0, &windows.Overlapped{}); err != nil {
		_ = windows.CloseHandle(handle)
		if errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
			return 0, ErrDataDirInUse
		}
		return 0, fmt.Errorf("lock data directory: %w", err)
	}
	return handle, nil
}

func unlockFile(handle windows.Handle) error {
	err := windows.UnlockFileEx(handle, 0, 1, 0, &windows.Overlapped{})
	return errors.Join(err, windows.CloseHandle(handle))
}
