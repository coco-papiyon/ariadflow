// Package runner prepares and runs trusted Conductor workflows on Windows.
package runner

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf16"
	"unsafe"

	"golang.org/x/sys/windows"
)

const jobListAttribute = 0x0002000D // PROC_THREAD_ATTRIBUTE_JOB_LIST

type processResult struct {
	started        bool
	exitCode       *int
	stdout, stderr []byte
	truncated      bool
}

type limitedBuffer struct {
	bytes.Buffer
	limit     int
	truncated bool
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	n := len(p)
	if available := b.limit - b.Len(); n > available {
		p = p[:available]
		b.truncated = true
	}
	_, _ = b.Buffer.Write(p)
	return n, nil
}

func process(ctx context.Context, exe, dir string, args, env []string, limit int) (result processResult, err error) {
	return processInput(ctx, exe, dir, args, env, limit, "")
}

func processInput(ctx context.Context, exe, dir string, args, env []string, limit int, input string) (result processResult, err error) {
	if err := ctx.Err(); err != nil {
		return result, err
	}
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return result, err
	}
	defer func() {
		if job != 0 {
			_ = windows.CloseHandle(job)
		}
	}()
	info := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{}
	info.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	if _, err := windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info))); err != nil {
		return result, err
	}
	if input == "" {
		input = "NUL"
	}
	null, err := os.Open(input)
	if err != nil {
		return result, err
	}
	defer null.Close()
	out, outWrite, err := os.Pipe()
	if err != nil {
		return result, err
	}
	defer out.Close()
	defer outWrite.Close()
	errOut, errWrite, err := os.Pipe()
	if err != nil {
		return result, err
	}
	defer errOut.Close()
	defer errWrite.Close()

	child, err := launch(exe, dir, args, env, job, []*os.File{null, outWrite, errWrite})
	if err != nil {
		return result, err
	}
	result.started = true
	defer windows.CloseHandle(child)
	_ = outWrite.Close()
	_ = errWrite.Close()
	stdout, stderr := &limitedBuffer{limit: limit}, &limitedBuffer{limit: limit}
	copied := make(chan error, 2)
	// Use the bounded Write method even when io.Copy picks a ReaderFrom path.
	go func() { _, err := io.Copy(struct{ io.Writer }{stdout}, out); copied <- err }()
	go func() { _, err := io.Copy(struct{ io.Writer }{stderr}, errOut); copied <- err }()
	waited := make(chan error, 1)
	go func() {
		status, err := windows.WaitForSingleObject(child, windows.INFINITE)
		if err == nil && status != windows.WAIT_OBJECT_0 {
			err = fmt.Errorf("unexpected Windows process wait status %d", status)
		}
		waited <- err
	}()

	select {
	case err = <-waited:
	case <-ctx.Done():
		if status, _ := windows.WaitForSingleObject(child, 0); status != windows.WAIT_OBJECT_0 {
			err = errors.Join(ctx.Err(), windows.TerminateJobObject(job, 1))
		}
		// KILL_ON_JOB_CLOSE also covers an interrupted or failed termination call.
		err = errors.Join(err, windows.CloseHandle(job))
		job = 0
		err = errors.Join(err, <-waited)
	}
	if job != 0 {
		// A root can exit before descendants close their inherited pipe handles.
		err = errors.Join(err, windows.CloseHandle(job))
		job = 0
	}
	var exit uint32
	if codeErr := windows.GetExitCodeProcess(child, &exit); codeErr == nil {
		code := int(exit)
		result.exitCode = &code
	} else {
		err = errors.Join(err, codeErr)
	}
	err = errors.Join(err, <-copied, <-copied)
	result.stdout, result.stderr = stdout.Bytes(), stderr.Bytes()
	result.truncated = stdout.truncated
	return result, err
}

func launch(exe, dir string, args, env []string, job windows.Handle, files []*os.File) (windows.Handle, error) {
	handles := make([]windows.Handle, len(files))
	current := windows.CurrentProcess()
	for i, file := range files {
		if err := windows.DuplicateHandle(current, windows.Handle(file.Fd()), current, &handles[i],
			0, true, windows.DUPLICATE_SAME_ACCESS); err != nil {
			return 0, err
		}
		defer windows.CloseHandle(handles[i])
	}
	attrs, err := windows.NewProcThreadAttributeList(2)
	if err != nil {
		return 0, err
	}
	defer attrs.Delete()
	if err := attrs.Update(jobListAttribute, unsafe.Pointer(&job), unsafe.Sizeof(job)); err != nil {
		return 0, err
	}
	if err := attrs.Update(windows.PROC_THREAD_ATTRIBUTE_HANDLE_LIST, unsafe.Pointer(&handles[0]),
		uintptr(len(handles))*unsafe.Sizeof(handles[0])); err != nil {
		return 0, err
	}
	startup := windows.StartupInfoEx{ProcThreadAttributeList: attrs.List()}
	startup.Cb = uint32(unsafe.Sizeof(startup))
	startup.Flags = windows.STARTF_USESTDHANDLES
	startup.StdInput, startup.StdOutput, startup.StdErr = handles[0], handles[1], handles[2]
	path, err := windows.UTF16PtrFromString(exe)
	if err != nil {
		return 0, err
	}
	commandLine, err := windows.UTF16PtrFromString(windows.ComposeCommandLine(append([]string{exe}, args...)))
	if err != nil {
		return 0, err
	}
	workingDir, err := windows.UTF16PtrFromString(dir)
	if err != nil {
		return 0, err
	}
	block := utf16.Encode([]rune(strings.Join(env, "\x00") + "\x00\x00"))
	var proc windows.ProcessInformation
	flags := uint32(windows.CREATE_NO_WINDOW | windows.CREATE_UNICODE_ENVIRONMENT | windows.EXTENDED_STARTUPINFO_PRESENT)
	if err := windows.CreateProcess(path, commandLine, nil, nil, true, flags, &block[0], workingDir,
		&startup.StartupInfo, &proc); err != nil {
		return 0, err
	}
	_ = windows.CloseHandle(proc.Thread)
	return proc.Process, nil
}

func environment(extra ...string) []string {
	keys := []string{"APPDATA", "CODEX_HOME", "COMMONPROGRAMFILES", "COMSPEC", "HOME", "LOCALAPPDATA", "PATH", "PATHEXT",
		"PROGRAMDATA", "PROGRAMFILES", "PROGRAMFILES(X86)", "SYSTEMDRIVE", "SYSTEMROOT", "TEMP", "TMP", "USERPROFILE", "WINDIR"}
	env := append([]string{}, extra...)
	for _, key := range keys {
		if value, ok := os.LookupEnv(key); ok {
			env = append(env, key+"="+value)
		}
	}
	slices.SortFunc(env, func(a, b string) int { return strings.Compare(strings.ToUpper(a), strings.ToUpper(b)) })
	return env
}

func privateDirectory(path string) error {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return err
	}
	sd, err := windows.SecurityDescriptorFromString("D:P(A;OICI;FA;;;" + user.User.Sid.String() + ")")
	if err != nil {
		return err
	}
	name, err := windows.UTF16PtrFromString(filepath.Clean(path))
	if err != nil {
		return err
	}
	sa := &windows.SecurityAttributes{Length: uint32(unsafe.Sizeof(windows.SecurityAttributes{})), SecurityDescriptor: sd}
	return windows.CreateDirectory(name, sa)
}
