package helps

import (
	"hash/maphash"
	"strings"
	"sync"

	"github.com/tiktoken-go/tokenizer"
)

// claudeTokenCacheGeneration is the number of counts in each of the two cache generations.
const claudeTokenCacheGeneration = 1 << 16

// claudeTokenCache remembers the token count of each text segment, because every turn of a
// conversation repeats the earlier ones. It keeps hashes and counts, never text.
type claudeTokenCache struct {
	mu       sync.Mutex
	seed     maphash.Seed
	current  map[claudeTokenKey]uint32
	previous map[claudeTokenKey]uint32
}

type claudeTokenKey struct {
	hash uint64
	size int
}

var sharedClaudeTokenCache = newClaudeTokenCache()

func newClaudeTokenCache() *claudeTokenCache {
	return &claudeTokenCache{seed: maphash.MakeSeed(), current: make(map[claudeTokenKey]uint32)}
}

// count returns the token count of strings.Join(segments, "\n"). Segments must be trimmed and
// not empty: then a token spans a joining newline only when the next segment starts with "/",
// so those segments are counted together and all others on their own.
func (c *claudeTokenCache) count(enc tokenizer.Codec, segments []string) (int64, error) {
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
		tokens, err := c.countText(enc, text, end < len(segments))
		if err != nil {
			return 0, err
		}
		total += int64(tokens)
		start = end
	}
	return total, nil
}

func (c *claudeTokenCache) countText(enc tokenizer.Codec, text string, newline bool) (uint32, error) {
	var hash maphash.Hash
	hash.SetSeed(c.seed)
	_, _ = hash.WriteString(enc.GetName())
	_, _ = hash.WriteString(text)
	key := claudeTokenKey{size: len(text)}
	if newline {
		_ = hash.WriteByte('\n')
		key.size++
	}
	key.hash = hash.Sum64()
	if tokens, ok := c.lookup(key); ok {
		return tokens, nil
	}
	if newline {
		text += "\n"
	}
	tokens, err := enc.Count(text)
	if err != nil {
		return 0, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.store(key, uint32(tokens))
	return uint32(tokens), nil
}

func (c *claudeTokenCache) lookup(key claudeTokenKey) (uint32, bool) {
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
func (c *claudeTokenCache) store(key claudeTokenKey, tokens uint32) {
	if len(c.current) >= claudeTokenCacheGeneration {
		c.previous, c.current = c.current, make(map[claudeTokenKey]uint32)
	}
	c.current[key] = tokens
}
