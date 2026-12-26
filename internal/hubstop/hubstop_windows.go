//go:build windows

package hubstop

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

const pollInterval = 50 * time.Millisecond

// eventName is the same for every spelling of the config path. The Global namespace reaches from
// a user's desktop or SSH session to the session without a desktop that a Scheduled Task runs in.
func eventName(configPath string) (*uint16, error) {
	path, err := filepath.Abs(configPath)
	if err != nil {
		return nil, err
	}
	// Also expands short names such as RUNNER~1.
	if resolved, errResolve := filepath.EvalSymlinks(path); errResolve == nil {
		path = resolved
	}
	sum := sha256.Sum256([]byte(strings.ToLower(path)))
	return windows.UTF16PtrFromString(fmt.Sprintf(`Global\t3code-proxy-stop-%x`, sum[:16]))
}

// Listen calls stop once when a Request for this config arrives. The event stays open until the
// process exits, because Request takes its disappearance as the exit.
func Listen(configPath string, stop func()) error {
	name, err := eventName(configPath)
	if err != nil {
		return err
	}
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return fmt.Errorf("read the current user: %w", err)
	}
	// This user, administrators and the system, whether or not either side is elevated.
	descriptor, err := windows.SecurityDescriptorFromString(
		fmt.Sprintf("D:P(A;;GA;;;SY)(A;;GA;;;BA)(A;;GA;;;%s)", user.User.Sid))
	if err != nil {
		return fmt.Errorf("build the access list: %w", err)
	}
	attributes := &windows.SecurityAttributes{SecurityDescriptor: descriptor}
	attributes.Length = uint32(unsafe.Sizeof(*attributes))
	// Resets itself when the wait below ends, so that it never stops a later hub.
	event, err := windows.CreateEvent(attributes, 0, 0, name)
	if event == 0 {
		return fmt.Errorf("create the stop event: %w", err)
	}
	go func() {
		if result, _ := windows.WaitForSingleObject(event, windows.INFINITE); result == windows.WAIT_OBJECT_0 {
			stop()
		}
	}()
	return nil
}

// Request asks the hub that runs with this config to stop and waits until its process is gone.
func Request(configPath string, timeout time.Duration) error {
	name, err := eventName(configPath)
	if err != nil {
		return err
	}
	event, err := windows.OpenEvent(windows.EVENT_MODIFY_STATE, false, name)
	if errors.Is(err, windows.ERROR_FILE_NOT_FOUND) {
		return ErrNotRunning
	}
	if err != nil {
		return fmt.Errorf("reach the hub: %w", err)
	}
	errSet := windows.SetEvent(event)
	// An open handle would keep the event alive after the hub.
	if errClose := windows.CloseHandle(event); errSet == nil {
		errSet = errClose
	}
	if errSet != nil {
		return fmt.Errorf("signal the hub: %w", errSet)
	}
	for deadline := time.Now().Add(timeout); time.Now().Before(deadline); time.Sleep(pollInterval) {
		event, err = windows.OpenEvent(windows.SYNCHRONIZE, false, name)
		if errors.Is(err, windows.ERROR_FILE_NOT_FOUND) {
			return nil
		}
		if err == nil {
			_ = windows.CloseHandle(event)
		}
	}
	return ErrTimeout
}
