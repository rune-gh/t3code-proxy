//go:build windows

package hubstop

import (
	"bufio"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestMain doubles as the hub: a process that listens, says so, and exits when it is told to.
func TestMain(m *testing.M) {
	config := os.Getenv("HUBSTOP_TEST_CONFIG")
	if config == "" {
		os.Exit(m.Run())
	}
	stopped := make(chan struct{})
	if err := Listen(config, func() { close(stopped) }); err != nil {
		panic(err)
	}
	_, _ = os.Stdout.WriteString("ready\n")
	<-stopped
	if os.Getenv("HUBSTOP_TEST_HANG") != "" {
		<-time.After(time.Hour) // select {} would end the process as a deadlock
	}
	os.Exit(7)
}

func startHub(t *testing.T, config string, env ...string) *exec.Cmd {
	t.Helper()
	hub := exec.Command(os.Args[0])
	hub.Env = append(append(os.Environ(), "HUBSTOP_TEST_CONFIG="+config), env...)
	out, err := hub.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err = hub.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = hub.Process.Kill() })
	if line, errRead := bufio.NewReader(out).ReadString('\n'); errRead != nil || strings.TrimSpace(line) != "ready" {
		t.Fatalf("hub said %q: %v", line, errRead)
	}
	return hub
}

func writeConfig(t *testing.T, name string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestRequestStopsOnlyTheHubOfThatConfig(t *testing.T) {
	config, other := writeConfig(t, "Config.yaml"), writeConfig(t, "Config.yaml")
	hub, bystander := startHub(t, config), startHub(t, other)

	t.Chdir(filepath.Dir(config))
	if err := Request("CONFIG.YAML", time.Minute); err != nil {
		t.Fatalf("Request: %v", err)
	}
	var exit *exec.ExitError
	if err := hub.Wait(); !errors.As(err, &exit) || exit.ExitCode() != 7 {
		t.Fatalf("hub ended with %v, want its own exit code 7", err)
	}
	if err := Request(config, time.Minute); !errors.Is(err, ErrNotRunning) {
		t.Fatalf("second Request = %v, want ErrNotRunning", err)
	}

	// The request must not linger and stop the next hub of the same config.
	next := startHub(t, config)
	if err := Request(config, time.Minute); err != nil {
		t.Fatalf("Request to the next hub: %v", err)
	}
	_ = next.Wait()
	if err := Request(other, time.Minute); err != nil {
		t.Fatalf("the other hub was not running any more: %v", err)
	}
	_ = bystander.Wait()
}

func TestRequestReportsAHubThatDoesNotExit(t *testing.T) {
	config := writeConfig(t, "config.yaml")
	startHub(t, config, "HUBSTOP_TEST_HANG=1")
	if err := Request(config, 300*time.Millisecond); !errors.Is(err, ErrTimeout) {
		t.Fatalf("Request = %v, want ErrTimeout", err)
	}
}
