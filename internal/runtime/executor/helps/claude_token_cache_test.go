package helps

import (
	"errors"
	"math/rand"
	"os"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"

	"github.com/MoeForge/moego/base64"
	"github.com/tiktoken-go/tokenizer"
)

// recordingClaudeCodec counts with the real tokenizer and records what it was given.
type recordingClaudeCodec struct {
	tokenizer.Codec
	texts []string
	err   error
}

func (c *recordingClaudeCodec) Count(text string) (int, error) {
	c.texts = append(c.texts, text)
	if c.err != nil {
		return 0, c.err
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

// checkClaudeTokenCount compares a first and a remembered count with tokenizing the whole text.
func checkClaudeTokenCount(t *testing.T, cache *claudeTokenCache, enc tokenizer.Codec, segments []string) {
	t.Helper()
	want, err := enc.Count(strings.Join(segments, "\n"))
	if err != nil {
		t.Fatalf("Count() error = %v", err)
	}
	for _, pass := range []string{"first", "remembered"} {
		got, errCount := cache.count(enc, segments)
		if errCount != nil {
			t.Fatalf("%s count() error = %v", pass, errCount)
		}
		if got != int64(want) {
			t.Fatalf("%s count(%.300q) = %d, want %d", pass, segments, got, want)
		}
	}
}

// claudeTokenAtoms stress token boundaries: "/" and newlines join punctuation, an apostrophe
// extends a word, numbers split every 3 digits, and marks and spaces attach to their neighbours.
var claudeTokenAtoms = []string{
	"a", "B", "word", " ", "  ", "\n", "\r\n", "\n\n  ", "\t", "/", "//", ".", "(", "-", "'", "'s", "'LL", "7", "123", "\u0663",
	"é", "e\u0301", "\u0301", "İ", "ǅ", "ʰ", "中文", "ひらがな", "한국어", "ไทย", "עברית", "，", "。", "🙂", "👩‍💻", "\u00a0", "\u2028", "\u3000",
	"\u200b", "²", "\x00", "\x85", "\xff", "\xe4\xb8", "\xf0\x9f", "\ufffd", "<|endoftext|>",
}

func TestClaudeTokenCacheCountsRandomTextExactly(t *testing.T) {
	enc := newRecordingClaudeCodec(t).Codec
	cache := newClaudeTokenCache()
	rng := rand.New(rand.NewSource(1))
	for range 10_000 {
		var segments []string
		for range 1 + rng.Intn(5) {
			var text strings.Builder
			for range 1 + rng.Intn(8) {
				text.WriteString(claudeTokenAtoms[rng.Intn(len(claudeTokenAtoms))])
			}
			appendClaudeTokenString(&segments, text.String())
		}
		checkClaudeTokenCount(t, cache, enc, segments)
	}
}

func TestClaudeTokenCacheCountsLongTextExactly(t *testing.T) {
	enc := newRecordingClaudeCodec(t).Codec
	rng := rand.New(rand.NewSource(1))
	random := make([]byte, 6_000)
	_, _ = rng.Read(random)
	code, err := os.ReadFile("claude_input_tokens.go")
	if err != nil {
		t.Fatal(err)
	}
	for name, text := range map[string]string{
		"one letter":      strings.Repeat("A", 4_000),
		"mixed separator": strings.Repeat("-=", 2_000),
		"box drawing":     strings.Repeat("─", 1_300),
		"spaces":          "a" + strings.Repeat(" ", 4_000) + "b",
		"emoji":           strings.Repeat("🙂👩‍💻🎉", 300),
		"Chinese run":     strings.Repeat("天地玄黄宇宙洪荒", 160),
		"mixed scripts":   strings.Repeat("Привет мир, 你好 world! こんにちは 123 안녕 ", 80),
		"base64":          base64.StdEncoding.EncodeToString(random),
		"random bytes":    string(random),
		"code":            string(code),
	} {
		t.Run(name, func(t *testing.T) {
			text = strings.TrimSpace(text)
			checkClaudeTokenCount(t, newClaudeTokenCache(), enc, []string{"user", text, "/after", "assistant", text})
		})
	}
}

// Every character once as a whole segment, so as the last and first character next to a newline.
func TestClaudeTokenCacheCountsEveryCharacterExactly(t *testing.T) {
	enc := newRecordingClaudeCodec(t).Codec
	cache := newClaudeTokenCache()
	var segments []string
	for r := rune(1); r <= utf8.MaxRune; r++ {
		if r == 0x3400 {
			r = 0xa000 // Unified ideographs share one class.
		} else if r == 0xac00 {
			r = 0xe000 // So do Hangul syllables. Surrogates are not characters.
		} else if r == 0x20000 {
			r = 0xe0000 // So do the rarer ideographs.
		} else if r == 0xf0000 {
			break // Private use.
		}
		appendClaudeTokenString(&segments, string(r))
		if len(segments) == 200 {
			checkClaudeTokenCount(t, cache, enc, segments)
			segments = segments[:0]
		}
	}
}

func TestClaudeTokenCacheCountsOnlyNewTurns(t *testing.T) {
	enc := newRecordingClaudeCodec(t)
	cache := newClaudeTokenCache()
	if _, err := cache.count(enc, []string{"system prompt", "first question", "first answer", "tools"}); err != nil {
		t.Fatalf("count() error = %v", err)
	}
	enc.texts = nil
	if _, err := cache.count(enc, []string{"system prompt", "first question", "first answer", "second question", "tools"}); err != nil {
		t.Fatalf("count() error = %v", err)
	}
	if len(enc.texts) != 1 || enc.texts[0] != "second question\n" {
		t.Fatalf("tokenized %q, want only the new turn", enc.texts)
	}
}

func TestClaudeTokenCacheForgetsFailedCounts(t *testing.T) {
	enc := newRecordingClaudeCodec(t)
	cache := newClaudeTokenCache()
	enc.err = errors.New("count failed")
	if _, err := cache.count(enc, []string{"question"}); !errors.Is(err, enc.err) {
		t.Fatalf("count() error = %v, want %v", err, enc.err)
	}
	checkClaudeTokenCount(t, cache, enc.Codec, []string{"question"})
}

func TestClaudeTokenCacheIsBounded(t *testing.T) {
	cache := newClaudeTokenCache()
	key := func(i int) claudeTokenKey { return claudeTokenKey{hash: uint64(i)} }
	last := 3 * claudeTokenCacheGeneration
	for i := range last + 1 {
		cache.store(key(i), uint32(i))
	}
	if size := len(cache.current) + len(cache.previous); size > 2*claudeTokenCacheGeneration {
		t.Fatalf("cache holds %d counts, want at most %d", size, 2*claudeTokenCacheGeneration)
	}
	if tokens, ok := cache.lookup(key(last - 1)); !ok || tokens != uint32(last-1) {
		t.Fatalf("lookup(recent) = %d, %t, want it remembered", tokens, ok)
	}
	if _, ok := cache.lookup(key(0)); ok {
		t.Fatal("lookup(oldest) found a count that should be gone")
	}
}

func TestClaudeTokenCacheIsSharedSafely(t *testing.T) {
	enc := newRecordingClaudeCodec(t).Codec
	cache := newClaudeTokenCache()
	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() {
			rng := rand.New(rand.NewSource(1)) // The same texts in every goroutine.
			for range 100 {
				text := claudeTokenAtoms[rng.Intn(20)] + "x"
				want, _ := enc.Count("user\n" + strings.TrimSpace(text))
				if got, err := cache.count(enc, []string{"user", strings.TrimSpace(text)}); err != nil || got != int64(want) {
					t.Errorf("count(%q) = %d, %v, want %d", text, got, err, want)
				}
			}
		})
	}
	wg.Wait()
}
