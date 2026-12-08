package llm

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
)

// Cache stores adjudication verdicts so a violation that survives a rebase or
// reappears in a later MR costs zero model calls.
type Cache interface {
	Get(key string) (Verdict, bool)
	Put(key string, v Verdict)
}

// keyVersion participates in every cache key. Bump it whenever the review
// prompt, the verdict schema, or the batching changes in a way that could flip
// a verdict, so stale verdicts are never reused across such a change.
const keyVersion = "1"

// KeyFor builds a stable cache key from everything that can change a verdict.
func KeyFor(model, ruleID, snippet, context string) string {
	h := sha256.New()
	for _, part := range []string{keyVersion, model, ruleID, snippet, context} {
		fmt.Fprintf(h, "%d:%s\x00", len(part), part)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// MemoryCache is the always-on per-run cache.
type MemoryCache struct {
	mu sync.RWMutex
	m  map[string]Verdict
}

func NewMemoryCache() *MemoryCache { return &MemoryCache{m: map[string]Verdict{}} }

func (c *MemoryCache) Get(key string) (Verdict, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	v, ok := c.m[key]
	return v, ok
}

func (c *MemoryCache) Put(key string, v Verdict) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.m[key] = v
}

// FileCache persists verdicts across CI runs. Entries are one JSON file each so
// a corrupt entry can be skipped instead of poisoning the whole cache.
type FileCache struct {
	Dir string
	mem *MemoryCache
}

func NewFileCache(dir string) (*FileCache, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("create cache dir %s: %w", dir, err)
	}
	return &FileCache{Dir: dir, mem: NewMemoryCache()}, nil
}

func (c *FileCache) path(key string) string {
	return filepath.Join(c.Dir, key+".json")
}

func (c *FileCache) Get(key string) (Verdict, bool) {
	if v, ok := c.mem.Get(key); ok {
		return v, true
	}
	raw, err := os.ReadFile(c.path(key))
	if err != nil {
		return Verdict{}, false
	}
	var v Verdict
	if err := json.Unmarshal(raw, &v); err != nil {
		return Verdict{}, false
	}
	c.mem.Put(key, v)
	return v, true
}

func (c *FileCache) Put(key string, v Verdict) {
	c.mem.Put(key, v)
	raw, err := json.Marshal(v)
	if err != nil {
		return
	}
	tmp := c.path(key) + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o644); err != nil {
		return
	}
	_ = os.Rename(tmp, c.path(key))
}
