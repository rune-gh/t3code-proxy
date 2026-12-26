// Package repolint enforces repository rules that used to live as prose in AGENTS.md.
// Each failure message carries the rule and the fix, so the rule shows up exactly when
// someone breaks it. Ratchet baselines live in testdata/; regenerate them with
//
//	go test ./internal/repolint -run TestRatchets -update
//
// only when the count went down, or when a reviewer accepted a new exception.
package repolint

import (
	"flag"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"unicode"
)

var update = flag.Bool("update", false, "rewrite ratchet baselines in testdata/")

// mainModuleRoots are scanned by every rule. examples/ holds separate modules and is
// scanned only by the import, log.Fatal and comment-language rules.
var mainModuleRoots = []string{"cmd", "internal", "sdk", "test"}

type goFile struct {
	rel  string // slash-separated path from the repository root
	fset *token.FileSet
	ast  *ast.File
	test bool
	main bool // part of the main module (not examples/)
}

var (
	loadOnce sync.Once
	loaded   []goFile
	loadErr  error
	repoRoot string
)

func files(t *testing.T) []goFile {
	t.Helper()
	loadOnce.Do(func() {
		repoRoot, loadErr = findRoot()
		if loadErr != nil {
			return
		}
		for _, dir := range append(append([]string{}, mainModuleRoots...), "examples") {
			loadErr = filepath.WalkDir(filepath.Join(repoRoot, dir), func(p string, d fs.DirEntry, err error) error {
				if err != nil {
					return err
				}
				if d.IsDir() {
					switch d.Name() {
					case "testdata", "node_modules", "vendor":
						return filepath.SkipDir
					}
					return nil
				}
				if !strings.HasSuffix(p, ".go") {
					return nil
				}
				fset := token.NewFileSet()
				f, errParse := parser.ParseFile(fset, p, nil, parser.ParseComments|parser.SkipObjectResolution)
				if errParse != nil {
					return errParse
				}
				rel, _ := filepath.Rel(repoRoot, p)
				rel = filepath.ToSlash(rel)
				loaded = append(loaded, goFile{
					rel:  rel,
					fset: fset,
					ast:  f,
					test: strings.HasSuffix(p, "_test.go"),
					main: !strings.HasPrefix(rel, "examples/"),
				})
				return nil
			})
			if loadErr != nil {
				return
			}
		}
	})
	if loadErr != nil {
		t.Fatalf("load Go files: %v", loadErr)
	}
	return loaded
}

func findRoot() (string, error) {
	dir, err := os.Getwd()
	if err != nil {
		return "", err
	}
	for {
		if _, errStat := os.Stat(filepath.Join(dir, "go.mod")); errStat == nil {
			if _, errAgents := os.Stat(filepath.Join(dir, "Makefile")); errAgents == nil {
				return dir, nil
			}
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", fmt.Errorf("repository root not found")
		}
		dir = parent
	}
}

// importNames maps the local names a file uses for the given import paths.
func importNames(f *ast.File, paths ...string) map[string]string {
	out := map[string]string{}
	for _, imp := range f.Imports {
		p, _ := strconv.Unquote(imp.Path.Value)
		for _, want := range paths {
			if p != want {
				continue
			}
			name := path.Base(p)
			if imp.Name != nil {
				name = imp.Name.Name
			}
			out[name] = p
		}
	}
	return out
}

// rootIdent unwraps call chains such as log.WithError(err).Fatal to the leading identifier.
func rootIdent(e ast.Expr) *ast.Ident {
	for {
		switch v := e.(type) {
		case *ast.Ident:
			return v
		case *ast.SelectorExpr:
			e = v.X
		case *ast.CallExpr:
			e = v.Fun
		case *ast.ParenExpr:
			e = v.X
		default:
			return nil
		}
	}
}

func pos(f goFile, p token.Pos) string {
	return fmt.Sprintf("%s:%d", f.rel, f.fset.Position(p).Line)
}

func TestNoBannedImports(t *testing.T) {
	banned := map[string]string{
		"github.com/tidwall/gjson": "github.com/MoeForge/moego/ojson",
		"github.com/tidwall/sjson": "github.com/MoeForge/moego/ojson (mutate an *ojson.Doc)",
		"encoding/base64":          "github.com/MoeForge/moego/base64",
	}
	for _, f := range files(t) {
		for _, imp := range f.ast.Imports {
			p, _ := strconv.Unquote(imp.Path.Value)
			if repl, ok := banned[p]; ok {
				t.Errorf("%s imports %s; use %s", pos(f, imp.Pos()), p, repl)
			}
		}
	}
}

func TestNoProcessExitingLogCalls(t *testing.T) {
	fatal := map[string]bool{"Fatal": true, "Fatalf": true, "Fatalln": true}
	for _, f := range files(t) {
		if f.test {
			continue
		}
		names := importNames(f.ast, "log", "github.com/sirupsen/logrus")
		if len(names) == 0 {
			continue
		}
		ast.Inspect(f.ast, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok || !fatal[sel.Sel.Name] {
				return true
			}
			if id := rootIdent(sel.X); id != nil && names[id.Name] != "" {
				t.Errorf("%s calls %s.%s, which exits the process; return an error and log it through logrus instead",
					pos(f, call.Pos()), id.Name, sel.Sel.Name)
			}
			return true
		})
	}
}

func isCJK(r rune) bool {
	return unicode.In(r, unicode.Han, unicode.Hangul, unicode.Hiragana, unicode.Katakana)
}

// stripQuoted removes "..." and `...` spans so comments may quote non-English test data.
func stripQuoted(s string) string {
	var b strings.Builder
	var open rune
	for _, r := range s {
		switch {
		case open != 0:
			if r == open {
				open = 0
			}
		case r == '"' || r == '`':
			open = r
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

func TestCommentsAreEnglish(t *testing.T) {
	for _, f := range files(t) {
		for _, group := range f.ast.Comments {
			for _, c := range group.List {
				if strings.ContainsFunc(stripQuoted(c.Text), isCJK) {
					t.Errorf("%s has a non-English comment; comments are English only, translate it", pos(f, c.Pos()))
				}
			}
		}
	}
}

// TestExecutorPackageHoldsOnlyExecutors keeps helpers out of internal/runtime/executor/.
// A non-test file there must share its provider prefix with an executor file
// (<provider>_executor.go or <provider>_websockets_executor.go).
func TestExecutorPackageHoldsOnlyExecutors(t *testing.T) {
	dir := filepath.Join(repoRootFor(t), "internal", "runtime", "executor")
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	providers := map[string]bool{}
	var sources []string
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		sources = append(sources, name)
		if strings.HasSuffix(name, "_executor.go") {
			providers[strings.SplitN(name, "_", 2)[0]] = true
		}
	}
	for _, name := range sources {
		if !providers[strings.SplitN(name, "_", 2)[0]] {
			t.Errorf("internal/runtime/executor/%s is not part of a provider executor; move shared helpers to internal/runtime/executor/helps/", name)
		}
	}
}

func repoRootFor(t *testing.T) string {
	t.Helper()
	files(t)
	return repoRoot
}

// ---- ratchets ----------------------------------------------------------------------

type ratchet struct {
	name   string
	file   string // baseline under testdata/
	policy string
	count  func(goFile) int
}

var ojsonWriteFuncs = map[string]bool{
	"Set": true, "SetBytes": true, "SetOptions": true, "SetBytesOptions": true,
	"SetRaw": true, "SetRawBytes": true, "SetRawOptions": true, "SetRawBytesOptions": true,
	"Delete": true, "DeleteBytes": true,
}

var ratchets = []ratchet{
	{
		name: "raw ojson writes",
		file: "ojson_raw_writes.txt",
		policy: "Mutate JSON through an *ojson.Doc (ojson.NewDoc / ojson.NewDocString), pass the *ojson.Doc " +
			"across mutation stages and serialize once at the exit (doc.Bytes() / doc.String()). " +
			"Package-level ojson.Set*/Delete* on raw []byte or string payloads are legacy.",
		count: func(f goFile) int {
			if f.test || !f.main {
				return 0
			}
			names := importNames(f.ast, "github.com/MoeForge/moego/ojson")
			n := 0
			ast.Inspect(f.ast, func(node ast.Node) bool {
				call, ok := node.(*ast.CallExpr)
				if !ok {
					return true
				}
				if sel, ok := call.Fun.(*ast.SelectorExpr); ok && ojsonWriteFuncs[sel.Sel.Name] {
					if id, ok := sel.X.(*ast.Ident); ok && names[id.Name] != "" {
						n++
					}
				}
				return true
			})
			return n
		},
	},
	{
		name: "network timeouts",
		file: "network_timeouts.txt",
		policy: "Timeouts are allowed only while acquiring credentials. Once an upstream connection is " +
			"established, do not set timeouts or deadlines on any later network behavior. Reviewed " +
			"exceptions: Codex websocket liveness deadlines, wsrelay session deadlines, the management " +
			"APICall timeout, the quota-history per-account sample timeout, the one-minute per-read " +
			"timeout of account and discover-models upstream model-list reads (sdk/cliproxy/account_models.go; like the " +
			"quota-history sample, a background read, not client traffic), the HTTP/2 liveness PING deadline " +
			"(cmd/server/http2_liveness.go; it closes a silent connection whose peer does not answer PINGs or " +
			"refuses them, a cutoff the owner accepted), the ping before a Codex request reuses a connection " +
			"(internal/runtime/executor/helps/chrome_reuse.go; no request is waiting on the connection yet, and " +
			"without a pong the request opens a new one), and cmd/fetch_* utilities. " +
			"If the new site is credential acquisition or one of those, regenerate the baseline with -update.",
		count: func(f goFile) int {
			if f.test || !f.main || strings.HasPrefix(f.rel, "test/") {
				return 0
			}
			ctx := importNames(f.ast, "context")
			n := 0
			ast.Inspect(f.ast, func(node ast.Node) bool {
				switch v := node.(type) {
				case *ast.CallExpr:
					sel, ok := v.Fun.(*ast.SelectorExpr)
					if !ok {
						return true
					}
					switch sel.Sel.Name {
					case "WithTimeout", "WithDeadline", "WithTimeoutCause", "WithDeadlineCause":
						if id, ok := sel.X.(*ast.Ident); ok && ctx[id.Name] != "" {
							n++
						}
					case "SetDeadline", "SetReadDeadline", "SetWriteDeadline":
						n++
					}
				case *ast.KeyValueExpr:
					if id, ok := v.Key.(*ast.Ident); ok {
						switch id.Name {
						case "Timeout", "ResponseHeaderTimeout", "TLSHandshakeTimeout", "HandshakeTimeout":
							n++
						}
					}
				}
				return true
			})
			return n
		},
	},
	{
		name: "time.Sleep in tests",
		file: "test_sleeps.txt",
		policy: "Do not use wall-clock time.Sleep in TTL, expiry, ordering or eviction tests: timer " +
			"granularity (about 15.6ms on Windows) and CI jitter make them flaky. Use a controllable clock " +
			"(nowFunc / mock clock), explicit timestamps, or channels and other deterministic synchronization.",
		count: func(f goFile) int {
			if !f.test || !f.main {
				return 0
			}
			names := importNames(f.ast, "time")
			n := 0
			ast.Inspect(f.ast, func(node ast.Node) bool {
				call, ok := node.(*ast.CallExpr)
				if !ok {
					return true
				}
				if sel, ok := call.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "Sleep" {
					if id, ok := sel.X.(*ast.Ident); ok && names[id.Name] != "" {
						n++
					}
				}
				return true
			})
			return n
		},
	},
}

func TestRatchets(t *testing.T) {
	all := files(t)
	for _, r := range ratchets {
		t.Run(r.name, func(t *testing.T) {
			current := map[string]int{}
			for _, f := range all {
				if n := r.count(f); n > 0 {
					current[f.rel] += n
				}
			}
			baselinePath := filepath.Join("testdata", r.file)
			if *update {
				writeBaseline(t, baselinePath, current)
				return
			}
			baseline := readBaseline(t, baselinePath)
			var grew, shrank []string
			for file, n := range current {
				if n > baseline[file] {
					grew = append(grew, fmt.Sprintf("  %s: %d (baseline %d)", file, n, baseline[file]))
				}
			}
			for file, n := range baseline {
				if current[file] < n {
					shrank = append(shrank, fmt.Sprintf("  %s: %d (baseline %d)", file, current[file], n))
				}
			}
			sort.Strings(grew)
			sort.Strings(shrank)
			if len(grew) > 0 {
				t.Errorf("new %s:\n%s\n%s", r.name, strings.Join(grew, "\n"), r.policy)
			}
			if len(shrank) > 0 {
				t.Errorf("%s went down; tighten the baseline with `go test ./internal/repolint -run TestRatchets -update`:\n%s",
					r.name, strings.Join(shrank, "\n"))
			}
		})
	}
}

func readBaseline(t *testing.T, p string) map[string]int {
	t.Helper()
	raw, err := os.ReadFile(p)
	if err != nil {
		t.Fatalf("read baseline: %v", err)
	}
	out := map[string]int{}
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		countStr, file, ok := strings.Cut(line, " ")
		n, errAtoi := strconv.Atoi(countStr)
		if !ok || errAtoi != nil {
			t.Fatalf("%s: bad baseline line %q", p, line)
		}
		out[file] = n
	}
	return out
}

func writeBaseline(t *testing.T, p string, counts map[string]int) {
	t.Helper()
	keys := make([]string, 0, len(counts))
	for k := range counts {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	b.WriteString("# count path - generated by `go test ./internal/repolint -run TestRatchets -update`\n")
	for _, k := range keys {
		fmt.Fprintf(&b, "%d %s\n", counts[k], k)
	}
	if err := os.WriteFile(p, []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}
}
