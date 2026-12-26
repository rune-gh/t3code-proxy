package auth

import (
	"context"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"os"
	"path"
	"strings"
	"testing"
	"time"
)

func TestRegisterExecutorSchedulesRefreshesDeferredForItsAbsence(t *testing.T) {
	ctx := context.Background()
	manager := NewManager(nil, nil, nil)
	loop := newAuthAutoRefreshLoop(manager, time.Hour, 1)
	manager.refreshLoop = loop
	now := time.Now()
	registerIssue6199ExpiredAuth(t, manager, "deferred", now)

	due := func() bool {
		loop.applyDirty(now)
		next, ok := loop.peek()
		return ok && !next.After(now)
	}
	deferRefresh := func() {
		t.Helper()
		if !due() {
			t.Fatal("expired account is not due")
		}
		loop.handleDue(ctx, now)
		if due() {
			t.Fatal("an account without an executor stayed due")
		}
	}

	deferRefresh()
	manager.RegisterExecutor(schedulerTestExecutor{provider: issue6199RefreshProvider})
	if !due() {
		t.Fatal("the first executor did not make the deferred refresh due")
	}

	manager.UnregisterExecutor(issue6199RefreshProvider)
	deferRefresh()
	manager.RegisterExecutor(schedulerTestExecutor{provider: issue6199RefreshProvider})
	if !due() {
		t.Fatal("an executor registered after a removal did not make the deferred refresh due")
	}
}

// The service registers an executor once per account, so work per registration
// must not depend on the pool, or a large pool takes quadratic time to load.
func TestRegisterExecutorPerAccountStaysLinear(t *testing.T) {
	const accounts = 200
	manager := NewManager(nil, nil, nil)
	loop := newAuthAutoRefreshLoop(manager, time.Hour, 1)
	manager.refreshLoop = loop
	for i := range accounts {
		registerIssue6199ExpiredAuth(t, manager, fmt.Sprintf("linear-%d", i), time.Now())
	}
	loop.drainDirty()

	rescheduled := 0
	for range accounts {
		manager.RegisterExecutor(schedulerTestExecutor{provider: issue6199RefreshProvider})
		rescheduled += len(loop.drainDirty())
	}
	if rescheduled != accounts {
		t.Fatalf("%d registrations rescheduled %d refreshes, want each of the %d accounts once", accounts, rescheduled, accounts)
	}
}

type emptyPackageImporter struct{}

func (emptyPackageImporter) Import(importPath string) (*types.Package, error) {
	imported := types.NewPackage(importPath, path.Base(importPath))
	imported.MarkComplete()
	return imported, nil
}

// RegisterExecutor does not reschedule refreshes when it replaces an executor.
// That is right only while no refresh time depends on which executor is bound,
// so the code that decides those times must never look one up. The one other
// use, handleDueAuth waiting for a missing executor, is tested above.
func TestRefreshTimesDoNotDependOnTheExecutor(t *testing.T) {
	entries, errRead := os.ReadDir(".")
	if errRead != nil {
		t.Fatal(errRead)
	}
	fileSet := token.NewFileSet()
	var files []*ast.File
	for _, entry := range entries {
		if name := entry.Name(); strings.HasSuffix(name, ".go") && !strings.HasSuffix(name, "_test.go") {
			file, errParse := parser.ParseFile(fileSet, name, nil, 0)
			if errParse != nil {
				t.Fatal(errParse)
			}
			files = append(files, file)
		}
	}
	// Imports are left empty, which breaks code using them but not this package's
	// own names, the only ones that matter here.
	info := &types.Info{Defs: map[*ast.Ident]types.Object{}, Uses: map[*ast.Ident]types.Object{}}
	config := types.Config{Importer: emptyPackageImporter{}, Error: func(error) {}}
	checked, _ := config.Check("auth", fileSet, files, info)
	bodies := make(map[types.Object]*ast.FuncDecl)
	for _, file := range files {
		for _, declaration := range file.Decls {
			if function, ok := declaration.(*ast.FuncDecl); ok {
				bodies[info.Defs[function.Name]] = function
			}
		}
	}
	member := func(name string) types.Object {
		object, _, _ := types.LookupFieldOrMethod(checked.Scope().Lookup("Manager").Type(), true, checked, name)
		if object == nil {
			t.Fatalf("Manager.%s is gone", name)
		}
		return object
	}
	executors, executorType := member("executors"), checked.Scope().Lookup("ProviderExecutor")
	if executorType == nil {
		t.Fatal("ProviderExecutor is gone")
	}

	queue := []types.Object{member("nextRefreshCheckAt"), member("shouldRefresh")}
	reached := map[types.Object]bool{queue[0]: true, queue[1]: true}
	for len(queue) > 0 {
		function := queue[0]
		queue = queue[1:]
		ast.Inspect(bodies[function], func(node ast.Node) bool {
			identifier, ok := node.(*ast.Ident)
			if !ok {
				return true
			}
			used := info.Uses[identifier]
			if used != nil && (used == executors || used == executorType) {
				t.Errorf("%s: %s helps decide when a login is refreshed and uses %s, so RegisterExecutor must reschedule on every replacement", fileSet.Position(identifier.Pos()), function.Name(), used.Name())
			}
			if bodies[used] != nil && !reached[used] {
				reached[used] = true
				queue = append(queue, used)
			}
			return true
		})
	}
	// If the walk stopped reaching known helpers, it would prove nothing.
	for _, helper := range []types.Object{member("codexAutoRefreshUnavailable"), checked.Scope().Lookup("devinQuotaRevalidateAt"), checked.Scope().Lookup("ProviderRefreshLead")} {
		if helper == nil || !reached[helper] {
			t.Errorf("the walk does not reach %v", helper)
		}
	}
}
