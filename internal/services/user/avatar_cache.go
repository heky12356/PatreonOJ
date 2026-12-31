package user

import (
	"bytes"
	"context"
	"encoding/json"
	"log"
	"path"
	"strings"
	"sync"
	"time"
)

const (
	avatarSourceUpload   = "upload"
	avatarSourceGravatar = "gravatar"
	avatarSourcePixel    = "pixel"

	avatarCacheMaxItems = 256
	avatarCacheMaxBytes = 16 << 20
	avatarMaxFileBytes  = 1 << 20
	avatarOSSOpTimeout  = 3 * time.Second
)

type avatarCacheMeta struct {
	UUID          string    `json:"uuid"`
	ProfileSig    string    `json:"profile_sig"`
	Source        string    `json:"source"`
	ETag          string    `json:"etag,omitempty"`
	LastModified  string    `json:"last_modified,omitempty"`
	HashAlgorithm string    `json:"hash_algorithm,omitempty"`
	FetchedAt     time.Time `json:"fetched_at"`
	FreshUntil    time.Time `json:"fresh_until"`
	StaleUntil    time.Time `json:"stale_until"`
	HasImageFile  bool      `json:"has_image_file"`
}

type avatarCacheEntry struct {
	meta avatarCacheMeta
	body []byte
	used uint64
}

type avatarObjectStore struct {
	bucket string
	prefix string
	get    func(ctx context.Context, bucket, key string) ([]byte, error)
	put    func(ctx context.Context, bucket, key string, data []byte, contentType string) error
	del    func(ctx context.Context, bucket, key string) error
}

func (s *avatarObjectStore) enabled() bool {
	return s != nil && s.bucket != "" && s.prefix != "" && s.get != nil && s.put != nil
}

func (s *avatarObjectStore) keys(uuid string) (metaKey, imageKey string) {
	return s.prefix + uuid + ".json", s.prefix + uuid + ".png"
}

type avatarCache struct {
	store    *avatarObjectStore
	maxItems int
	maxBytes int

	mu    sync.Mutex
	items map[string]*avatarCacheEntry
	bytes int
	clock uint64
}

func newAvatarCache(store *avatarObjectStore) *avatarCache {
	return &avatarCache{
		store:    store,
		maxItems: avatarCacheMaxItems,
		maxBytes: avatarCacheMaxBytes,
		items:    make(map[string]*avatarCacheEntry),
	}
}

func safeAvatarCacheKey(uuid string) bool {
	if uuid == "" || uuid == "." || uuid == ".." {
		return false
	}
	if strings.ContainsAny(uuid, `/\:*?"<>|%?#`+"\x00") {
		return false
	}
	return path.Clean(uuid) == uuid
}

func (c *avatarCache) Get(ctx context.Context, uuid string) (*avatarCacheEntry, bool) {
	if !safeAvatarCacheKey(uuid) {
		return nil, false
	}
	c.mu.Lock()
	if item, ok := c.items[uuid]; ok {
		c.clock++
		item.used = c.clock
		cloned := cloneAvatarCacheEntry(item)
		c.mu.Unlock()
		return cloned, true
	}
	c.mu.Unlock()

	if !c.store.enabled() {
		return nil, false
	}
	ossEntry, ok := c.loadFromOSS(ctx, uuid)
	if !ok {
		return nil, false
	}
	c.putMemory(ossEntry)
	return cloneAvatarCacheEntry(ossEntry), true
}

func (c *avatarCache) Put(ctx context.Context, entry *avatarCacheEntry, persist bool) {
	if entry == nil || !safeAvatarCacheKey(entry.meta.UUID) {
		return
	}
	cloned := cloneAvatarCacheEntry(entry)
	c.putMemory(cloned)
	if persist && c.store.enabled() {
		if err := c.saveToOSS(ctx, cloned); err != nil {
			log.Printf("[avatar] 写入 OSS 缓存失败 uuid=%s prefix=%s err=%v", cloned.meta.UUID, c.store.prefix, err)
		}
	}
}

func (c *avatarCache) UpdateMeta(ctx context.Context, uuid string, expectedSig string, mutate func(*avatarCacheMeta)) {
	if !safeAvatarCacheKey(uuid) {
		return
	}
	var toPersist *avatarCacheEntry
	c.mu.Lock()
	if item, ok := c.items[uuid]; ok && (expectedSig == "" || item.meta.ProfileSig == expectedSig) {
		mutate(&item.meta)
		c.clock++
		item.used = c.clock
		if item.meta.HasImageFile {
			toPersist = cloneAvatarCacheEntry(item)
		}
	}
	c.mu.Unlock()

	if toPersist != nil && c.store.enabled() {
		if err := c.saveMetaOnlyToOSS(ctx, toPersist.meta); err != nil {
			log.Printf("[avatar] 更新 OSS 缓存元数据失败 uuid=%s err=%v", uuid, err)
		}
	}
}

func (c *avatarCache) Delete(ctx context.Context, uuid string) {
	if !safeAvatarCacheKey(uuid) {
		return
	}
	c.mu.Lock()
	if old, ok := c.items[uuid]; ok {
		c.bytes -= len(old.body)
		delete(c.items, uuid)
	}
	c.mu.Unlock()

	if !c.store.enabled() || c.store.del == nil {
		return
	}
	opCtx, cancel := context.WithTimeout(ctx, avatarOSSOpTimeout)
	defer cancel()
	metaKey, imageKey := c.store.keys(uuid)
	_ = c.store.del(opCtx, c.store.bucket, metaKey)
	_ = c.store.del(opCtx, c.store.bucket, imageKey)
}

func (c *avatarCache) putMemory(entry *avatarCacheEntry) {
	if len(entry.body) > avatarMaxFileBytes {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	uuid := entry.meta.UUID
	if old, ok := c.items[uuid]; ok {
		c.bytes -= len(old.body)
		delete(c.items, uuid)
	}
	for len(c.items) >= c.maxItems || c.bytes+len(entry.body) > c.maxBytes {
		oldest := ""
		var stamp uint64
		for k, v := range c.items {
			if oldest == "" || v.used < stamp {
				oldest = k
				stamp = v.used
			}
		}
		if oldest == "" {
			break
		}
		c.bytes -= len(c.items[oldest].body)
		delete(c.items, oldest)
	}
	c.clock++
	entry.used = c.clock
	c.items[uuid] = entry
	c.bytes += len(entry.body)
}

func (c *avatarCache) loadFromOSS(ctx context.Context, uuid string) (*avatarCacheEntry, bool) {
	opCtx, cancel := context.WithTimeout(ctx, avatarOSSOpTimeout)
	defer cancel()

	metaKey, imageKey := c.store.keys(uuid)
	rawMeta, err := c.store.get(opCtx, c.store.bucket, metaKey)
	if err != nil {
		return nil, false
	}
	var meta avatarCacheMeta
	if err := json.Unmarshal(rawMeta, &meta); err != nil || meta.UUID != uuid {
		if c.store.del != nil {
			_ = c.store.del(opCtx, c.store.bucket, metaKey)
			_ = c.store.del(opCtx, c.store.bucket, imageKey)
		}
		return nil, false
	}
	var body []byte
	if meta.HasImageFile {
		body, err = c.store.get(opCtx, c.store.bucket, imageKey)
		if err != nil || len(body) == 0 || len(body) > avatarMaxFileBytes {
			if c.store.del != nil {
				_ = c.store.del(opCtx, c.store.bucket, metaKey)
				_ = c.store.del(opCtx, c.store.bucket, imageKey)
			}
			return nil, false
		}
	}
	return &avatarCacheEntry{meta: meta, body: body}, true
}

func (c *avatarCache) saveToOSS(ctx context.Context, entry *avatarCacheEntry) error {
	opCtx, cancel := context.WithTimeout(ctx, avatarOSSOpTimeout)
	defer cancel()

	metaKey, imageKey := c.store.keys(entry.meta.UUID)
	if entry.meta.HasImageFile && len(entry.body) > 0 {
		if err := c.store.put(opCtx, c.store.bucket, imageKey, entry.body, "image/png"); err != nil {
			return err
		}
	} else if c.store.del != nil {
		_ = c.store.del(opCtx, c.store.bucket, imageKey)
	}
	rawMeta, err := json.Marshal(entry.meta)
	if err != nil {
		return err
	}
	return c.store.put(opCtx, c.store.bucket, metaKey, rawMeta, "application/json")
}

func (c *avatarCache) saveMetaOnlyToOSS(ctx context.Context, meta avatarCacheMeta) error {
	opCtx, cancel := context.WithTimeout(ctx, avatarOSSOpTimeout)
	defer cancel()

	metaKey, _ := c.store.keys(meta.UUID)
	rawMeta, err := json.Marshal(meta)
	if err != nil {
		return err
	}
	return c.store.put(opCtx, c.store.bucket, metaKey, rawMeta, "application/json")
}

func cloneAvatarCacheEntry(in *avatarCacheEntry) *avatarCacheEntry {
	if in == nil {
		return nil
	}
	var body []byte
	if len(in.body) > 0 {
		body = make([]byte, len(in.body))
		copy(body, in.body)
	}
	return &avatarCacheEntry{
		meta: in.meta,
		body: body,
		used: in.used,
	}
}

// bytesReader 封装字节切片供 OSS 上传使用。
func bytesReader(data []byte) *bytes.Reader {
	return bytes.NewReader(data)
}
