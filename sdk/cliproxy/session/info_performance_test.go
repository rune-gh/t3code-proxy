package session

import (
	"strings"
	"testing"

	"github.com/rune-oai/t3code-proxy/internal/benchtest"
	"github.com/rune-oai/t3code-proxy/internal/util"
)

// fastestNsPerOp runs the two benchmarks in interleaved rounds and returns the fastest
// ns/op of each, so a burst of machine load during one round cannot fail the ratio check.
func fastestNsPerOp(rounds int, a, b func(*testing.B)) (int64, int64) {
	var bestA, bestB int64
	for i := 0; i < rounds; i++ {
		if ns := benchtest.Run(20, a).NsPerOp(); bestA == 0 || ns < bestA {
			bestA = ns
		}
		if ns := benchtest.Run(20, b).NsPerOp(); bestB == 0 || ns < bestB {
			bestB = ns
		}
	}
	return bestA, bestB
}

func largeSessionlessPayload() []byte {
	return []byte(`{"messages":["` + strings.Repeat("x", 1<<20) + `"]}`)
}

func singleLookupBenchmark(payload []byte) func(*testing.B) {
	return func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			root := util.ParseGJSONBytesNoCopy(payload)
			if root.Get("missing_session_id").Exists() {
				b.Fatal("unexpected session ID")
			}
		}
	}
}

func TestHasExplicitSessionDoesNotRescanLargePayload(t *testing.T) {
	payload := largeSessionlessPayload()
	single, detection := fastestNsPerOp(5, singleLookupBenchmark(payload), func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			if hasExplicitSession(nil, payload) {
				b.Fatal("unexpected explicit session")
			}
		}
	})

	if detection > single*12 {
		t.Fatalf("explicit session detection rescans large payload: detection %d ns/op, single lookup %d ns/op", detection, single)
	}
}

func TestExtractSessionInfoDoesNotRescanLargePayload(t *testing.T) {
	payload := largeSessionlessPayload()
	single, extraction := fastestNsPerOp(5, singleLookupBenchmark(payload), func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			if info, ok := ExtractSessionInfo(nil, payload, nil); ok {
				b.Fatalf("unexpected session: %q", info.SessionID)
			}
		}
	})

	// A request without session fields must not rescan a large message for every candidate key.
	if extraction > single*12 {
		t.Fatalf("session extraction rescans large payload: extraction %d ns/op, single lookup %d ns/op", extraction, single)
	}
}
