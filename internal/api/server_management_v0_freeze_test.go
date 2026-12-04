package api

import (
	"flag"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

var updateV0Routes = flag.Bool("update-v0-routes", false, "rewrite testdata/v0_management_routes.txt")

// TestV0ManagementRoutesFrozen keeps the /v0/management surface fixed. T3 Code reads the hub
// through it (see test/t3code_contract_test.go), so routes must not disappear, and new
// management features belong under /v8/management.
func TestV0ManagementRoutesFrozen(t *testing.T) {
	t.Setenv("MANAGEMENT_PASSWORD", "freeze-test-key")
	server := newTestServer(t)
	var current []string
	for _, route := range server.engine.Routes() {
		if route.Path == "/v0/management" || strings.HasPrefix(route.Path, "/v0/management/") {
			current = append(current, route.Method+" "+route.Path)
		}
	}
	sort.Strings(current)
	snapshot := filepath.Join("testdata", "v0_management_routes.txt")
	if *updateV0Routes {
		if err := os.WriteFile(snapshot, []byte(strings.Join(current, "\n")+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	raw, err := os.ReadFile(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{}
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		want[line] = true
	}
	have := map[string]bool{}
	for _, r := range current {
		have[r] = true
		if !want[r] {
			t.Errorf("new route %s: add management features under /v8/management; /v0/management is a frozen compatibility surface", r)
		}
	}
	for r := range want {
		if !have[r] {
			t.Errorf("route %s was removed: /v0/management is a compatibility contract T3 Code and older clients depend on; restore it", r)
		}
	}
}
