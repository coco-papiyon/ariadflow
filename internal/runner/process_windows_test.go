package runner

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

func TestLauncherChild(t *testing.T) {
	switch os.Getenv("ARIADFLOW_TEST_PROCESS") {
	case "output":
		fmt.Fprint(os.Stdout, "stdout")
		fmt.Fprint(os.Stderr, "stderr")
		os.Exit(7)
	case "tree":
		cmd := exec.Command(os.Args[0], "-test.run=^TestLauncherGrandchild$")
		if err := cmd.Start(); err != nil {
			panic(err)
		}
		_ = cmd.Wait()
		os.Exit(0)
	}
}

func TestLauncherGrandchild(t *testing.T) {
	pidFile := os.Getenv("ARIADFLOW_TEST_PIDFILE")
	if pidFile == "" {
		return
	}
	if err := os.WriteFile(pidFile, []byte(strconv.Itoa(os.Getpid())), 0o600); err != nil {
		panic(err)
	}
	time.Sleep(time.Minute)
	os.Exit(0)
}

func TestWindowsProcessCapturesSeparateStreams(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	result, err := process(t.Context(), exe, t.TempDir(), []string{"-test.run=^TestLauncherChild$"},
		environment("ARIADFLOW_TEST_PROCESS=output"), 1024)
	if err != nil || !result.started || result.exitCode == nil || *result.exitCode != 7 ||
		string(result.stdout) != "stdout" || string(result.stderr) != "stderr" {
		t.Fatalf("wrong process result: %+v %v", result, err)
	}
}

func TestWindowsCancellationStopsDescendants(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "descendant.pid")
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := process(ctx, exe, dir, []string{"-test.run=^TestLauncherChild$"},
			environment("ARIADFLOW_TEST_PROCESS=tree", "ARIADFLOW_TEST_PIDFILE="+pidFile), 1024)
		done <- err
	}()
	var pid int
	for ctx.Err() == nil && pid == 0 {
		if data, err := os.ReadFile(pidFile); err == nil {
			pid, _ = strconv.Atoi(strings.TrimSpace(string(data)))
		}
		if pid == 0 {
			time.Sleep(20 * time.Millisecond)
		}
	}
	if pid == 0 {
		t.Fatal("Windows child never started")
	}
	handle, err := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(pid))
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(handle)
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("job did not finish after cancellation")
	}
	if status, err := windows.WaitForSingleObject(handle, 3000); err != nil || status != windows.WAIT_OBJECT_0 {
		t.Fatalf("descendant survived: %d %v", status, err)
	}
}

func TestWindowsJobClosesOnOwnerCrash(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if pidFile := os.Getenv("ARIADFLOW_TEST_CRASH_PIDFILE"); pidFile != "" {
		_, _ = process(t.Context(), exe, filepath.Dir(pidFile), []string{"-test.run=^TestLauncherChild$"},
			environment("ARIADFLOW_TEST_PROCESS=tree", "ARIADFLOW_TEST_PIDFILE="+pidFile), 1024)
		return
	}
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "crash-child.pid")
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	owner := exec.CommandContext(ctx, exe, "-test.run=^TestWindowsJobClosesOnOwnerCrash$")
	owner.Env = append(os.Environ(), "ARIADFLOW_TEST_CRASH_PIDFILE="+pidFile)
	if err := owner.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if owner.ProcessState == nil {
			_ = owner.Process.Kill()
			_ = owner.Wait()
		}
	}()
	var pid int
	for ctx.Err() == nil && pid == 0 {
		if data, err := os.ReadFile(pidFile); err == nil {
			pid, _ = strconv.Atoi(string(data))
		}
		if pid == 0 {
			time.Sleep(20 * time.Millisecond)
		}
	}
	if pid == 0 {
		t.Fatal("job owner did not start descendants")
	}
	child, err := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(pid))
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(child)
	if err := owner.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = owner.Wait()
	if status, err := windows.WaitForSingleObject(child, 3000); err != nil || status != windows.WAIT_OBJECT_0 {
		t.Fatalf("descendant survived owner termination: %d %v", status, err)
	}
}

func TestResultUsesProcessStatusBeforeJSON(t *testing.T) {
	valid := []byte(`{"version":1,"outcome":"completed","code":"done","message":"日本語"}`)
	for _, tc := range []struct {
		name             string
		stdout           []byte
		exit             int
		err              error
		success, confirm bool
	}{
		{"valid", valid, 0, nil, true, false},
		{"nonzero", valid, 1, nil, false, true},
		{"missing", nil, 0, nil, false, true},
		{"bad schema", []byte(`{"version":2}`), 0, nil, false, true},
		{"timeout", valid, 0, context.DeadlineExceeded, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result := classify(processResult{started: true, exitCode: &tc.exit, stdout: tc.stdout}, tc.err)
			if (result.ResultJSON != "") != tc.success || result.NeedsConfirmation != tc.confirm {
				t.Fatalf("unexpected contract result: %+v", result)
			}
		})
	}
}

func TestPruneKeepsActiveRunWithoutStopRequest(t *testing.T) {
	root := t.TempDir()
	now := time.Now()
	logs := make(map[string]string)
	for _, name := range []string{"active", "finished"} {
		dir := filepath.Join(root, "runs", name)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		logs[name] = filepath.Join(dir, "workflow.log")
		if err := os.WriteFile(logs[name], []byte("fixture"), 0o600); err != nil {
			t.Fatal(err)
		}
		old := now.Add(-logRetention - time.Hour)
		if err := os.Chtimes(logs[name], old, old); err != nil {
			t.Fatal(err)
		}
	}
	PruneLogs(root, now, map[string]bool{"active": false})
	if _, err := os.Stat(logs["active"]); err != nil {
		t.Fatalf("active log was deleted: %v", err)
	}
	if _, err := os.Stat(logs["finished"]); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expired finished log was retained: %v", err)
	}
}
