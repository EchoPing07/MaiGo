package pluginmarket

import (
	"strings"
	"sync"
	"time"

	"github.com/jellydator/ttlcache/v3"
	"golang.org/x/sync/singleflight"
)

// CacheInfo 对齐 market_cache.get 返回的缓存元数据
type CacheInfo struct {
	Hit              bool `json:"hit"`
	SharedRequest    bool `json:"shared_request"`
	TTLSeconds       int  `json:"ttl_seconds"`
	RemainingSeconds int  `json:"remaining_seconds"`
}

// marketCacheEntry 缓存值携带写入时刻与过期时刻；
// 按请求 TTL 写入 ttlcache 并调度过期驱逐，同时在 Get 内按调用方 TTL 复检。
type marketCacheEntry struct {
	storedAt  time.Time
	expiresAt time.Time
	value     any
}

// marketCacheFlight singleflight 的返回值，带上写入时刻供调用方计算剩余时间
type marketCacheFlight struct {
	storedAt time.Time
	value    any
	err      error
}

// MarketCache 对齐 plugin_market.cache.MarketCache：TTL 缓存并合并同一资源的并发请求。
//
// ttlcache 负责容量淘汰与命中时的 LRU 提升（关闭 touch-on-hit，
// TTL 不随读取续期），singleflight 负责合并同一 key 的在途加载。
type MarketCache struct {
	items *ttlcache.Cache[string, marketCacheEntry]
	group singleflight.Group

	// mu 保护 inflight、gen 与过期清理定时器
	mu         sync.Mutex
	inflight   map[string]struct{}
	gen        map[string]uint64
	pruneTimer *time.Timer
	pruneAt    time.Time

	now func() time.Time
}

// NewMarketCache 构造缓存，maxEntries 对齐 Python 默认 256
func NewMarketCache(maxEntries int) *MarketCache {
	if maxEntries <= 0 {
		maxEntries = 256
	}
	return &MarketCache{
		items: ttlcache.New(
			ttlcache.WithCapacity[string, marketCacheEntry](uint64(maxEntries)),
			ttlcache.WithDisableTouchOnHit[string, marketCacheEntry](),
		),
		inflight: map[string]struct{}{},
		gen:      map[string]uint64{},
		now:      time.Now,
	}
}

// Get 对齐 MarketCache.get：命中返回副本，未命中由唯一 owner 执行 loader
func (c *MarketCache) Get(key string, loader func() (any, error), ttl time.Duration, forceRefresh bool) (any, CacheInfo, error) {
	return c.get(key, loader, ttl, forceRefresh, true)
}

// GetReadOnly 读取不可变缓存快照，命中与回填均直接返回共享值而不做递归深拷贝
func (c *MarketCache) GetReadOnly(key string, loader func() (any, error), ttl time.Duration, forceRefresh bool) (any, CacheInfo, error) {
	return c.get(key, loader, ttl, forceRefresh, false)
}

func (c *MarketCache) get(key string, loader func() (any, error), ttl time.Duration, forceRefresh bool, clone bool) (any, CacheInfo, error) {
	if !forceRefresh {
		if entry, ok := c.load(key, ttl); ok {
			value := entry.value
			if clone {
				value = deepCopyJSON(value)
			}
			return value, c.info(ttl, entry.storedAt, true, false), nil
		}
	}

	owner := c.markInflight(key)
	defer c.clearInflight(key, owner)

	result, err, _ := c.group.Do(key, func() (any, error) {
		// 双检：拿到 singleflight 之前可能已有其他 goroutine 写入缓存。
		if !forceRefresh {
			if entry, ok := c.load(key, ttl); ok {
				return marketCacheFlight{storedAt: entry.storedAt, value: entry.value}, nil
			}
		}
		// 记录代数：loader 执行期间发生 Invalidate 时不能回填失效缓存。
		generation := c.generation(key)
		value, loadErr := loader()
		if loadErr != nil {
			return marketCacheFlight{err: loadErr}, nil
		}
		// TTL 从拉取完成时计算，慢请求不消耗缓存有效期。
		storedAt := c.now()
		c.store(key, generation, storedAt, ttl, value)
		return marketCacheFlight{storedAt: storedAt, value: value}, nil
	})
	if err != nil {
		return nil, CacheInfo{}, err
	}
	flight, ok := result.(marketCacheFlight)
	if !ok {
		return nil, CacheInfo{}, errMarketCacheResult
	}
	if flight.err != nil {
		return nil, CacheInfo{}, flight.err
	}
	value := flight.value
	if clone {
		value = deepCopyJSON(value)
	}
	return value, c.info(ttl, flight.storedAt, false, !owner), nil
}

// markInflight 记录本次调用是否为该 key 的在途 owner
func (c *MarketCache) markInflight(key string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, exists := c.inflight[key]; exists {
		return false
	}
	c.inflight[key] = struct{}{}
	return true
}

func (c *MarketCache) clearInflight(key string, owner bool) {
	if !owner {
		return
	}
	c.mu.Lock()
	delete(c.inflight, key)
	// 代数只在在途期间有意义；owner 结束时清理，避免 map 随缓存键无限增长。
	delete(c.gen, key)
	c.mu.Unlock()
}

func (c *MarketCache) generation(key string) uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.gen[key]
}

// load 读取仍在 TTL 内的条目
func (c *MarketCache) load(key string, ttl time.Duration) (marketCacheEntry, bool) {
	item := c.items.Get(key)
	if item == nil {
		return marketCacheEntry{}, false
	}
	if item.IsExpired() {
		c.items.Delete(key)
		return marketCacheEntry{}, false
	}
	entry := item.Value()
	now := c.now()
	if !entry.expiresAt.IsZero() && !now.Before(entry.expiresAt) {
		c.items.Delete(key)
		return marketCacheEntry{}, false
	}
	if now.Sub(entry.storedAt) >= ttl {
		return marketCacheEntry{}, false
	}
	return entry, true
}

// store 在代数未变时写入；Invalidate 已把代数推进则丢弃这次结果。
// 检查与写入在同一把锁内完成，避免 Invalidate 与回填交错。
func (c *MarketCache) store(key string, generation uint64, storedAt time.Time, ttl time.Duration, value any) {
	if ttl <= 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.gen[key] != generation {
		return
	}
	c.items.Set(key, marketCacheEntry{
		storedAt:  storedAt,
		expiresAt: storedAt.Add(ttl),
		value:     value,
	}, ttl)
	c.schedulePruneLocked(ttl)
}

func (c *MarketCache) schedulePruneLocked(delay time.Duration) {
	if delay <= 0 {
		delay = time.Millisecond
	}
	target := time.Now().Add(delay)
	if c.pruneTimer != nil && !c.pruneAt.IsZero() && !target.Before(c.pruneAt) {
		return
	}
	if c.pruneTimer != nil {
		c.pruneTimer.Stop()
	}
	c.pruneAt = target
	c.pruneTimer = time.AfterFunc(delay, c.pruneExpired)
}

func (c *MarketCache) pruneExpired() {
	c.items.DeleteExpired()
	now := c.now()
	var soonest time.Duration
	hasRemaining := false
	for _, key := range c.items.Keys() {
		item := c.items.Get(key)
		if item == nil {
			continue
		}
		if item.IsExpired() {
			c.items.Delete(key)
			continue
		}
		entry := item.Value()
		if !entry.expiresAt.IsZero() {
			remaining := entry.expiresAt.Sub(now)
			if remaining <= 0 {
				c.items.Delete(key)
				continue
			}
			if !hasRemaining || remaining < soonest {
				soonest = remaining
				hasRemaining = true
			}
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.pruneTimer = nil
	c.pruneAt = time.Time{}
	if hasRemaining {
		c.schedulePruneLocked(soonest)
	}
}

func (c *MarketCache) info(ttl time.Duration, storedAt time.Time, hit, shared bool) CacheInfo {
	remaining := ttl - c.now().Sub(storedAt)
	if remaining < 0 {
		remaining = 0
	}
	return CacheInfo{
		Hit:              hit,
		SharedRequest:    shared,
		TTLSeconds:       int(ttl / time.Second),
		RemainingSeconds: int(remaining / time.Second),
	}
}

// Invalidate 对齐 MarketCache.invalidate：删除前缀匹配的缓存。
//
// 与 Python 一致，已开始的在途加载不会被取消，但它的结果会因代数推进被丢弃，
// 不会回填失效缓存。
func (c *MarketCache) Invalidate(prefix string) {
	c.mu.Lock()
	for key := range c.inflight {
		if strings.HasPrefix(key, prefix) {
			c.gen[key]++
		}
	}
	c.mu.Unlock()
	for _, key := range c.items.Keys() {
		if strings.HasPrefix(key, prefix) {
			c.items.Delete(key)
		}
	}
}
