package helps

import (
	"context"
	"errors"
	"math/rand"
	"strings"
	"testing"

	"github.com/tiktoken-go/tokenizer"
)

// recordingClaudeCodec counts with the real tokenizer and records what it was given.
type recordingClaudeCodec struct {
	tokenizer.Codec
	texts   []string
	onCount func()
}

func (c *recordingClaudeCodec) Count(text string) (int, error) {
	c.texts = append(c.texts, text)
	if c.onCount != nil {
		c.onCount()
	}
	return c.Codec.Count(text)
}

func newRecordingClaudeCodec(t *testing.T) *recordingClaudeCodec {
	t.Helper()
	enc, err := tokenizer.Get(tokenizer.O200kBase)
	if err != nil {
		t.Fatalf("tokenizer.Get() error = %v", err)
	}
	return &recordingClaudeCodec{Codec: enc}
}

func plainClaudeCount(t *testing.T, enc tokenizer.Codec, segments []string) int64 {
	t.Helper()
	count, err := enc.Count(strings.Join(segments, "\n"))
	if err != nil {
		t.Fatalf("Count() error = %v", err)
	}
	return int64(count)
}

// claudeTokenAtoms stress token boundaries: "/" and newlines join punctuation, an apostrophe
// extends a word, numbers split every 3 digits, and marks and spaces attach to their neighbours.
var claudeTokenAtoms = []string{
	"a", "B", "word", " ", "  ", "\n", "\r\n", "\n\n  ", "\t", "/", "//", ".", "(", "-", "'", "'s", "'LL", "7", "123", "\u0663",
	"é", "e\u0301", "\u0301", "İ", "ǅ", "ʰ", "中文", "ひらがな", "한국어", "，", "。", "🙂", "👩‍💻", "\u00a0", "\u2028", "\u3000", "²", "\x00",
}

func randomClaudeText(rng *rand.Rand, atoms int) string {
	var text strings.Builder
	for range atoms {
		text.WriteString(claudeTokenAtoms[rng.Intn(len(claudeTokenAtoms))])
	}
	return strings.TrimSpace(text.String())
}

func TestClaudeTokenCounterMatchesPlainTokenizer(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	enc := newRecordingClaudeCodec(t)
	counter := newClaudeTokenCounter(enc)
	check := func(segments []string) {
		t.Helper()
		want := plainClaudeCount(t, enc.Codec, segments)
		for _, pass := range []string{"first", "remembered"} {
			got, err := counter.count(t.Context(), segments)
			if err != nil {
				t.Fatalf("%s count() error = %v", pass, err)
			}
			if got != want {
				t.Fatalf("%s count(%.300q) = %d, want %d", pass, segments, got, want)
			}
		}
	}
	for range 5000 {
		var segments []string
		for range 1 + rng.Intn(5) {
			if text := randomClaudeText(rng, 1+rng.Intn(8)); text != "" {
				segments = append(segments, text)
			}
		}
		check(segments)
	}

	enc.texts = nil
	check([]string{"before", randomClaudeText(rng, 100_000), "/after"})
	if len(enc.texts) < 3 {
		t.Fatalf("long text was tokenized in %d parts, want it split into blocks", len(enc.texts))
	}
}

func TestClaudeTokenCounterRemembersEarlierTurns(t *testing.T) {
	enc := newRecordingClaudeCodec(t)
	counter := newClaudeTokenCounter(enc)
	turns := []string{"system prompt", "first question", "first answer", "tools"}
	if _, err := counter.count(t.Context(), turns); err != nil {
		t.Fatalf("count() error = %v", err)
	}
	enc.texts = nil
	turns = []string{"system prompt", "first question", "first answer", "second question", "tools"}
	got, err := counter.count(t.Context(), turns)
	if err != nil {
		t.Fatalf("count() error = %v", err)
	}
	if want := plainClaudeCount(t, enc.Codec, turns); got != want {
		t.Fatalf("count() = %d, want %d", got, want)
	}
	if len(enc.texts) != 1 || enc.texts[0] != "second question\n" {
		t.Fatalf("tokenized %q, want only the new turn", enc.texts)
	}
}

func TestClaudeTokenCounterCutsLongRuns(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	lowercase := make([]byte, 20_000)
	for i := range lowercase {
		lowercase[i] = byte('a' + rng.Intn(26))
	}
	const chinese = "天地玄黄宇宙洪荒日月盈昃辰宿列张寒来暑往秋收冬藏"
	for _, tc := range []struct {
		name, text string
		maxOff     float64 // allowed share of the exact count
	}{
		{"one letter", strings.Repeat("A", 20_000), 0.01},
		{"random letters", string(lowercase), 0.01},
		{"Chinese without punctuation", strings.Repeat(chinese, 300), 0.01},
		{"spaces", "a" + strings.Repeat(" ", 20_000) + "b", 0.01},
		{"emoji", strings.Repeat("🙂🎉", 2_500), 0.01},
		{"separator", strings.Repeat("=", 20_000), 0.01},
		{"mixed separator", strings.Repeat("-=", 10_000), 0.10},
		{"box drawing", strings.Repeat("─", 7_000), 0.10},
		{"numbers", strings.Repeat("1234567", 3_000), 0},
		{"Chinese prose", strings.Repeat(chinese+"，"+chinese+"。", 200), 0},
		{"terminal width separators", strings.Repeat(strings.Repeat("─", 240)+"\n", 20), 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			enc := newRecordingClaudeCodec(t)
			got, err := newClaudeTokenCounter(enc).count(t.Context(), []string{strings.TrimSpace(tc.text)})
			if err != nil {
				t.Fatalf("count() error = %v", err)
			}
			want := plainClaudeCount(t, enc.Codec, []string{strings.TrimSpace(tc.text)})
			if off := float64(max(got-want, want-got)); off > tc.maxOff*float64(want) {
				t.Errorf("count() = %d, want %d within %.0f%%", got, want, 100*tc.maxOff)
			}
			for _, text := range enc.texts {
				if tc.maxOff > 0 && len(text) > claudeTokenMaxRun+4 {
					t.Fatalf("tokenized a run of %d bytes, want at most about %d", len(text), claudeTokenMaxRun)
				}
			}
		})
	}
}

// A failed attempt is stopped and the next attempt counts the same request.
func TestClaudeTokenCounterContinuesAfterStop(t *testing.T) {
	enc := newRecordingClaudeCodec(t)
	counter := newClaudeTokenCounter(enc)
	segments := []string{"one", "two", "three", "four"}

	ctx, cancel := context.WithCancel(t.Context())
	enc.onCount = func() {
		if len(enc.texts) == 2 {
			cancel()
		}
	}
	if _, err := counter.count(ctx, segments); !errors.Is(err, context.Canceled) {
		t.Fatalf("stopped count() error = %v, want context.Canceled", err)
	}
	if len(enc.texts) != 2 {
		t.Fatalf("tokenized %q after the stop, want 2 segments", enc.texts)
	}

	got, err := counter.count(t.Context(), segments)
	if err != nil {
		t.Fatalf("count() error = %v", err)
	}
	if want := plainClaudeCount(t, enc.Codec, segments); got != want {
		t.Fatalf("count() = %d, want %d", got, want)
	}
	if len(enc.texts) != len(segments) {
		t.Fatalf("tokenized %q, want each segment once", enc.texts)
	}
}

func TestClaudeTokenCounterBoundsItsCache(t *testing.T) {
	counter := newClaudeTokenCounter(nil)
	for key := range uint64(3*claudeTokenCacheGeneration + 1) {
		counter.store(key, uint32(key))
	}
	if size := len(counter.current) + len(counter.previous); size > 2*claudeTokenCacheGeneration {
		t.Fatalf("cache holds %d counts, want at most %d", size, 2*claudeTokenCacheGeneration)
	}
	recent := uint64(3*claudeTokenCacheGeneration - 1)
	if tokens, ok := counter.lookup(recent); !ok || tokens != uint32(recent) {
		t.Fatalf("lookup(recent) = %d, %t, want it remembered", tokens, ok)
	}
	if _, ok := counter.lookup(0); ok {
		t.Fatal("lookup(oldest) found a count that should be gone")
	}
}
