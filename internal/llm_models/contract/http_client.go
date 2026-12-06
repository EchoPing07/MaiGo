package contract

import (
	"container/list"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

// HandshakeTimeout 出站连接的握手超时
//
// 对齐 MaiBot 各客户端共用的 httpx 超时约定：连接与 TLS 握手都限时，
// 避免不可达 Provider 让整次调用卡死到上层超时。
const HandshakeTimeout = 10 * time.Second

const (
	llmTransportPoolMaxEntries  = 64
	llmTransportMaxIdleConns    = 64
	llmTransportMaxIdlePerHost  = 16
	llmTransportIdleConnTimeout = 90 * time.Second
)

type pooledTransportEntry struct {
	key       string
	transport *http.Transport
}

type llmTransportPool struct {
	mu      sync.Mutex
	order   *list.List
	entries map[string]*list.Element
}

var sharedLLMTransportPool = &llmTransportPool{
	order:   list.New(),
	entries: make(map[string]*list.Element),
}

func (p *llmTransportPool) get(key string) *http.Transport {
	p.mu.Lock()
	if elem, ok := p.entries[key]; ok {
		p.order.MoveToFront(elem)
		transport := elem.Value.(*pooledTransportEntry).transport
		p.mu.Unlock()
		return transport
	}
	transport := newLLMTransport()
	elem := p.order.PushFront(&pooledTransportEntry{key: key, transport: transport})
	p.entries[key] = elem
	var evicted []*http.Transport
	for len(p.entries) > llmTransportPoolMaxEntries {
		back := p.order.Back()
		if back == nil {
			break
		}
		p.order.Remove(back)
		entry := back.Value.(*pooledTransportEntry)
		delete(p.entries, entry.key)
		evicted = append(evicted, entry.transport)
	}
	p.mu.Unlock()
	for _, old := range evicted {
		old.CloseIdleConnections()
	}
	return transport
}

func newLLMTransport() *http.Transport {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.DialContext = (&net.Dialer{Timeout: HandshakeTimeout, KeepAlive: 30 * time.Second}).DialContext
	transport.TLSHandshakeTimeout = HandshakeTimeout
	transport.MaxIdleConns = llmTransportMaxIdleConns
	transport.MaxIdleConnsPerHost = llmTransportMaxIdlePerHost
	transport.IdleConnTimeout = llmTransportIdleConnTimeout
	return transport
}

func llmProxyIsolationKey() string {
	return strings.Join([]string{
		os.Getenv("HTTPS_PROXY"),
		os.Getenv("https_proxy"),
		os.Getenv("HTTP_PROXY"),
		os.Getenv("http_proxy"),
		os.Getenv("NO_PROXY"),
		os.Getenv("no_proxy"),
	}, "\x00")
}

// NewLLMHTTPClientForKey 按隔离键复用出站 HTTP Transport；同一隔离键共享连接池，不同隔离键隔离 TLS 会话
func NewLLMHTTPClientForKey(isolationKey string, totalTimeout time.Duration) *http.Client {
	poolKey := isolationKey + "\x00" + llmProxyIsolationKey()
	client := &http.Client{Transport: sharedLLMTransportPool.get(poolKey)}
	if totalTimeout > 0 {
		client.Timeout = totalTimeout
	}
	return client
}

// NewLLMHTTPClient 构造 LLM 出站 HTTP 客户端；totalTimeout 为 0 时不设整请求超时
func NewLLMHTTPClient(totalTimeout time.Duration) *http.Client {
	return NewLLMHTTPClientForKey("", totalTimeout)
}
