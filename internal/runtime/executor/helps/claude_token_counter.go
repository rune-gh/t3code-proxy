package helps

import (
	"context"
	"hash/maphash"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"github.com/tiktoken-go/tokenizer"
)

const (
	// claudeTokenMaxRun is the longest unbroken run, in bytes, that is tokenized whole. The
	// tokenizer takes quadratic time in the run length, so longer runs are cut into pieces.
	claudeTokenMaxRun = 1024
	// claudeTokenBlock bounds the text tokenized between two cancellation checks.
	claudeTokenBlock = 64 << 10
	// claudeTokenCacheGeneration is the number of counts in each of the two cache generations.
	claudeTokenCacheGeneration = 1 << 16
)

// claudeTokenCounter counts text segments and remembers each count, because every turn of a
// conversation repeats the earlier ones. It keeps hashes and counts, never text.
type claudeTokenCounter struct {
	enc  tokenizer.Codec
	seed maphash.Seed

	mu       sync.Mutex
	current  map[uint64]uint32
	previous map[uint64]uint32
}

func newClaudeTokenCounter(enc tokenizer.Codec) *claudeTokenCounter {
	return &claudeTokenCounter{enc: enc, seed: maphash.MakeSeed(), current: make(map[uint64]uint32)}
}

// count returns the token count of strings.Join(segments, "\n"). Segments must be trimmed and
// not empty: then a token spans a joining newline only when the next segment starts with "/",
// so those segments are counted together and all others on their own.
func (c *claudeTokenCounter) count(ctx context.Context, segments []string) (int64, error) {
	var total int64
	for start := 0; start < len(segments); {
		end := start + 1
		for end < len(segments) && segments[end][0] == '/' {
			end++
		}
		text := segments[start]
		if end > start+1 {
			text = strings.Join(segments[start:end], "\n")
		}
		tokens, err := c.countSegment(ctx, text, end < len(segments))
		if err != nil {
			return 0, err
		}
		total += int64(tokens)
		start = end
	}
	return total, nil
}

func (c *claudeTokenCounter) countSegment(ctx context.Context, text string, newline bool) (uint32, error) {
	var hash maphash.Hash
	hash.SetSeed(c.seed)
	_, _ = hash.WriteString(text)
	if newline {
		_ = hash.WriteByte('\n')
	}
	key := hash.Sum64()
	if tokens, ok := c.lookup(key); ok {
		return tokens, nil
	}
	if newline {
		text += "\n"
	}
	var tokens uint32
	for text != "" {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		cut := claudeTokenCut(text)
		n, err := c.enc.Count(text[:cut])
		if err != nil {
			return 0, err
		}
		tokens += uint32(n)
		text = text[cut:]
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.store(key, tokens)
	return tokens, nil
}

func (c *claudeTokenCounter) lookup(key uint64) (uint32, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if tokens, ok := c.current[key]; ok {
		return tokens, true
	}
	tokens, ok := c.previous[key]
	if ok {
		c.store(key, tokens)
	}
	return tokens, ok
}

// store must be called with mu held.
func (c *claudeTokenCounter) store(key uint64, tokens uint32) {
	if len(c.current) >= claudeTokenCacheGeneration {
		c.previous, c.current = c.current, make(map[uint64]uint32)
	}
	c.current[key] = tokens
}

type claudeRuneClass uint8

const (
	claudeRuneOther claudeRuneClass = iota
	claudeRuneSpace
	claudeRuneLetter
	claudeRuneNumber
)

// claudeTokenCut returns how much of text to tokenize next. A cut after a word changes no token,
// because only an apostrophe can extend a word. A cut inside a too long run can.
func claudeTokenCut(text string) int {
	class, runStart := claudeRuneOther, 0
	for i, r := range text {
		next := classifyClaudeRune(r)
		if next != class {
			if i >= claudeTokenBlock && class >= claudeRuneLetter && next < claudeRuneLetter && r != '\'' {
				return i
			}
			class, runStart = next, i
		} else if i-runStart >= claudeTokenMaxRun && class != claudeRuneNumber { // Numbers split every 3 digits.
			return i
		}
	}
	return len(text)
}

func classifyClaudeRune(r rune) claudeRuneClass {
	if r < utf8.RuneSelf {
		switch {
		case 'a' <= r && r <= 'z', 'A' <= r && r <= 'Z':
			return claudeRuneLetter
		case '0' <= r && r <= '9':
			return claudeRuneNumber
		case r == ' ', '\t' <= r && r <= '\r':
			return claudeRuneSpace
		}
		return claudeRuneOther
	}
	switch {
	case unicode.IsLetter(r), unicode.IsMark(r):
		return claudeRuneLetter
	case unicode.IsNumber(r):
		return claudeRuneNumber
	case unicode.IsSpace(r):
		return claudeRuneSpace
	}
	return claudeRuneOther
}
