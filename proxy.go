// Description: A simple HTTP reverse proxy that forwards requests to registered backends.
package main

import (
	"bytes"
	"container/heap"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	_ "embed"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"expvar"
	"flag"
	"fmt"
	"hash/maphash"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/pprof"
	"net/netip"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	runtimemetrics "runtime/metrics"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode/utf8"

	pb "github.com/SimonWaldherr/HARP/harp"
	"github.com/SimonWaldherr/HARP/internal/telemetry"
	"github.com/google/uuid"
	"github.com/quic-go/quic-go/http3"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
	"golang.org/x/net/http/httpguts"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/protobuf/proto"
)

// Config holds proxy configuration parameters.
type Config struct {
	EnablePrivateTunnels        bool                      `json:"enablePrivateTunnels"`
	PrivateTunnels              []PrivateTunnelRule       `json:"privateTunnels"`
	PrivateTunnelMaxConnections int                       `json:"privateTunnelMaxConnections"`
	MaxServices                 int                       `json:"maxServices"`
	GRPCTLSClientCA             string                    `json:"grpcTLSClientCA"`
	IdentityPolicy              IdentityPolicy            `json:"identityPolicy"`
	IdentityPolicyFile          string                    `json:"identityPolicyFile"`
	CompatibilityMode           string                    `json:"compatibilityMode"`
	GRPCPort                    string                    `json:"grpcPort"`
	HTTPPort                    string                    `json:"httpPort"`
	HTTP3Port                   string                    `json:"http3Port"`
	EnableGRPCTLS               bool                      `json:"enableGRPCTLS"`
	GRPCTLSCert                 string                    `json:"grpcTLSCert"`
	GRPCTLSKey                  string                    `json:"grpcTLSKey"`
	EnableHTTPS                 bool                      `json:"enableHTTPS"`
	HTTPSCert                   string                    `json:"httpsCert"`
	HTTPSKey                    string                    `json:"httpsKey"`
	EnableHTTP3                 bool                      `json:"enableHTTP3"`
	EnableCache                 bool                      `json:"enableCache"`
	CacheType                   string                    `json:"cacheType"`
	DiskCacheDir                string                    `json:"diskCacheDir"`
	CacheTTL                    string                    `json:"cacheTTL"`
	CacheMaxItems               int                       `json:"cacheMaxItems"`
	AllowedRegistration         []AllowedRegistrationRule `json:"allowedRegistration"`
	LogLevel                    string                    `json:"logLevel"`
	LoadBalancingStrategy       string                    `json:"loadBalancingStrategy"`

	// New optimization settings
	MaxConcurrentRequests   int      `json:"maxConcurrentRequests"`
	MaxConcurrentWebSockets int      `json:"maxConcurrentWebSockets"`
	RequestTimeout          string   `json:"requestTimeout"`
	EnableMetrics           bool     `json:"enableMetrics"`
	MetricsPort             string   `json:"metricsPort"`
	EnableHealthCheck       bool     `json:"enableHealthCheck"`
	HealthCheckPath         string   `json:"healthCheckPath"`
	ConnectionPoolSize      int      `json:"connectionPoolSize"`
	EnableRateLimit         bool     `json:"enableRateLimit"`
	RateLimitPerSecond      int      `json:"rateLimitPerSecond"`
	EnableCompression       bool     `json:"enableCompression"`
	MaxHeaderSize           int      `json:"maxHeaderSize"`
	ReadTimeout             string   `json:"readTimeout"`
	WriteTimeout            string   `json:"writeTimeout"`
	IdleTimeout             string   `json:"idleTimeout"`
	MaxRequestBodySize      int64    `json:"maxRequestBodySize"`
	EnableStreamingUploads  bool     `json:"enableStreamingUploads"`
	EnableCORS              bool     `json:"enableCORS"`
	CORSAllowedOrigins      string   `json:"corsAllowedOrigins"`
	GracefulShutdownDelay   string   `json:"gracefulShutdownDelay"`
	EnableAdminUI           bool     `json:"enableAdminUI"`
	AdminPath               string   `json:"adminPath"`
	AdminUsername           string   `json:"adminUsername"`
	AdminPassword           string   `json:"adminPassword"`
	AdminInsecureSkipAuth   bool     `json:"adminInsecureSkipAuth"`
	AdminAllowedCIDRs       []string `json:"adminAllowedCIDRs"`
	TrustedProxyCIDRs       []string `json:"trustedProxyCIDRs"`
}

type AllowedRegistrationRule struct {
	Route    string `json:"route"`
	Key      string `json:"key"`
	Username string `json:"username"`
	Password string `json:"password"`
}

type compiledAllowedRegistrationRule struct {
	methods  []string
	pattern  *regexp.Regexp
	route    string
	key      string
	username string
	password string
}

// Metrics structure for monitoring
type Metrics struct {
	RequestsTotal      *expvar.Int
	RequestDuration    *expvar.Map
	CacheHits          *expvar.Int
	CacheMisses        *expvar.Int
	BackendErrors      *expvar.Int
	ActiveConnections  *expvar.Int
	BackendsRegistered *expvar.Int
	RouteRequests      *expvar.Map
	RateLimited        *expvar.Int
	InflightRequests   *expvar.Int
	ActiveWebSockets   *expvar.Int
	ActiveStreams      *expvar.Int
	routeMetrics       sync.Map
	unmatched          *routeMetrics
}

type routeMetrics struct {
	requests       [routeMetricShardCount]atomic.Int64
	durationMillis [routeMetricShardCount]atomic.Int64
}

const routeMetricShardCount = 64

var (
	config                   Config
	metrics                  *Metrics
	allowedRegistrationRules []compiledAllowedRegistrationRule
	adminAllowedPrefixes     []netip.Prefix
	trustedProxyPrefixes     []netip.Prefix
)

const (
	loadBalancingRoundRobin    = "round_robin"
	loadBalancingFirst         = "first"
	loadBalancingLeast         = "least_connections"
	loadBalancingWeighted      = "weighted_round_robin"
	loadBalancingWeightedLeast = "weighted_least_connections"
)

var schedulerMetricNames = []string{
	"/sched/gomaxprocs:threads",
	"/sched/goroutines:goroutines",
	"/sched/goroutines/not-in-go:goroutines",
	"/sched/goroutines/runnable:goroutines",
	"/sched/goroutines/running:goroutines",
	"/sched/goroutines/waiting:goroutines",
	"/sched/goroutines-created:goroutines",
	"/sched/threads/total:threads",
}

// Initialize metrics
func initMetrics() {
	metrics = &Metrics{
		RequestsTotal:      expvar.NewInt("requests_total"),
		RequestDuration:    expvar.NewMap("request_duration_seconds"),
		CacheHits:          expvar.NewInt("cache_hits_total"),
		CacheMisses:        expvar.NewInt("cache_misses_total"),
		BackendErrors:      expvar.NewInt("backend_errors_total"),
		ActiveConnections:  expvar.NewInt("active_connections"),
		BackendsRegistered: expvar.NewInt("backends_registered"),
		RouteRequests:      expvar.NewMap("route_requests_total"),
		RateLimited:        expvar.NewInt("rate_limited_total"),
		InflightRequests:   expvar.NewInt("inflight_requests"),
		ActiveWebSockets:   expvar.NewInt("active_websockets"),
		ActiveStreams:      expvar.NewInt("active_streams"),
	}
	metrics.unmatched = metrics.routeMetricsFor("_unmatched")
}

func (m *Metrics) routeMetricsFor(route string) *routeMetrics {
	if existing, ok := m.routeMetrics.Load(route); ok {
		return existing.(*routeMetrics)
	}
	candidate := new(routeMetrics)
	actual, loaded := m.routeMetrics.LoadOrStore(route, candidate)
	if loaded {
		return actual.(*routeMetrics)
	}
	m.RouteRequests.Set(route, expvar.Func(func() any { return candidate.requestCount() }))
	m.RequestDuration.Set(route, expvar.Func(func() any { return candidate.durationMillisTotal() }))
	return candidate
}

func (m *Metrics) unmatchedRouteMetrics() *routeMetrics {
	if m.unmatched != nil {
		return m.unmatched
	}
	return m.routeMetricsFor("_unmatched")
}

func (m *routeMetrics) add(shard uint64, duration time.Duration) {
	index := shard & (routeMetricShardCount - 1)
	m.requests[index].Add(1)
	m.durationMillis[index].Add(int64(duration / time.Millisecond))
}

func (m *routeMetrics) requestCount() int64 {
	var total int64
	for i := range m.requests {
		total += m.requests[i].Load()
	}
	return total
}

func (m *routeMetrics) durationMillisTotal() int64 {
	var total int64
	for i := range m.durationMillis {
		total += m.durationMillis[i].Load()
	}
	return total
}

// Logging helpers.
func logDebug(format string, v ...interface{}) {
	if strings.ToUpper(config.LogLevel) == "DEBUG" {
		log.Printf("[DEBUG] "+format, v...)
	}
}
func logInfo(format string, v ...interface{})  { log.Printf("[INFO] "+format, v...) }
func logWarn(format string, v ...interface{})  { log.Printf("[WARN] "+format, v...) }
func logError(format string, v ...interface{}) { log.Printf("[ERROR] "+format, v...) }

// --- Enhanced Cache interfaces and implementations ---
type Cache interface {
	Get(key string) (*pb.HTTPResponse, bool)
	Set(key string, resp *pb.HTTPResponse)
	Delete(key string)
	Clear()
	Size() int
}

type MemoryCache struct {
	mu       sync.RWMutex
	items    map[string]*cacheItem
	expiry   cacheExpiryHeap
	maxItems int
	ttl      time.Duration
}

type cacheItem struct {
	key       string
	index     int
	resp      *pb.HTTPResponse
	expiresAt time.Time
}

func NewMemoryCache() *MemoryCache {
	maxItems := 1000 // Default max items
	if config.CacheMaxItems > 0 {
		maxItems = config.CacheMaxItems
	} else if legacyCompatibilityEnabled() && config.ConnectionPoolSize > 0 {
		// HARP v1 used connectionPoolSize solely as the cache-size input.
		maxItems = config.ConnectionPoolSize * 10
	}
	return &MemoryCache{
		items:    make(map[string]*cacheItem),
		maxItems: maxItems,
		ttl:      configuredCacheTTL(),
	}
}

func (mc *MemoryCache) Get(key string) (*pb.HTTPResponse, bool) {
	mc.mu.RLock()
	item, ok := mc.items[key]
	if !ok {
		mc.mu.RUnlock()
		return nil, false
	}
	expired := time.Now().After(item.expiresAt)
	resp := item.resp
	mc.mu.RUnlock()
	if expired {
		mc.mu.Lock()
		if current, ok := mc.items[key]; ok && time.Now().After(current.expiresAt) {
			mc.remove(current)
		}
		mc.mu.Unlock()
		return nil, false
	}
	return resp, true
}

func (mc *MemoryCache) Set(key string, resp *pb.HTTPResponse) {
	mc.mu.Lock()
	defer mc.mu.Unlock()

	ttl := mc.ttl
	if ttl <= 0 {
		ttl = configuredCacheTTL()
	}
	expiresAt := time.Now().Add(ttl)
	if item, ok := mc.items[key]; ok {
		// Refresh in place: replacing a key must not evict another response.
		item.resp = resp
		item.expiresAt = expiresAt
		heap.Fix(&mc.expiry, item.index)
		return
	}

	var item *cacheItem
	if len(mc.items) >= mc.maxItems && len(mc.expiry) > 0 {
		// The earliest expiry is at the root, including any expired entries.
		// Reuse its storage so a full cache does not allocate per eviction.
		item = mc.expiry[0]
		delete(mc.items, item.key)
		item.key, item.resp, item.expiresAt = key, resp, expiresAt
		heap.Fix(&mc.expiry, 0)
	} else {
		item = &cacheItem{key: key, resp: resp, expiresAt: expiresAt}
		heap.Push(&mc.expiry, item)
	}
	mc.items[key] = item
}

// remove requires mc.mu to be held for writing.
func (mc *MemoryCache) remove(item *cacheItem) {
	heap.Remove(&mc.expiry, item.index)
	delete(mc.items, item.key)
}

func (mc *MemoryCache) Delete(key string) {
	mc.mu.Lock()
	defer mc.mu.Unlock()
	if item, ok := mc.items[key]; ok {
		mc.remove(item)
	}
}

func (mc *MemoryCache) Clear() {
	mc.mu.Lock()
	defer mc.mu.Unlock()
	mc.items = make(map[string]*cacheItem)
	mc.expiry = nil
}

func (mc *MemoryCache) Size() int {
	mc.mu.RLock()
	defer mc.mu.RUnlock()
	return len(mc.items)
}

type DiskCache struct {
	dir   string
	ttl   time.Duration
	locks [64]sync.Mutex
}

var diskCacheLockSeed = maphash.MakeSeed()

func NewDiskCache(dir string) *DiskCache {
	if err := os.MkdirAll(dir, 0755); err != nil {
		logError("Error creating disk cache directory %s: %v", dir, err)
	}
	return &DiskCache{dir: dir, ttl: configuredCacheTTL()}
}

func (dc *DiskCache) cacheFile(key string) string {
	return filepath.Join(dc.dir, key+".json")
}

func (dc *DiskCache) Get(key string) (*pb.HTTPResponse, bool) {
	filename := dc.cacheFile(key)
	data, err := os.ReadFile(filename)
	if err != nil {
		return nil, false
	}
	var item struct {
		Resp      *pb.HTTPResponse `json:"resp"`
		ExpiresAt time.Time        `json:"expiresAt"`
	}
	if err := json.Unmarshal(data, &item); err != nil || item.Resp == nil {
		dc.removeIfUnchanged(filename, data)
		return nil, false
	}
	if time.Now().After(item.ExpiresAt) {
		dc.removeIfUnchanged(filename, data)
		return nil, false
	}
	return item.Resp, true
}

func (dc *DiskCache) Set(key string, resp *pb.HTTPResponse) {
	item := struct {
		Resp      *pb.HTTPResponse `json:"resp"`
		ExpiresAt time.Time        `json:"expiresAt"`
	}{
		Resp:      resp,
		ExpiresAt: time.Now().Add(dc.ttl),
	}
	data, err := json.Marshal(item)
	if err != nil {
		logError("Error marshaling cache item: %v", err)
		return
	}
	temp, err := os.CreateTemp(dc.dir, ".harp-cache-*.tmp")
	if err != nil {
		logError("Error creating temporary cache file: %v", err)
		return
	}
	tempName := temp.Name()
	defer os.Remove(tempName)
	if _, err := temp.Write(data); err != nil {
		_ = temp.Close()
		logError("Error writing temporary cache file: %v", err)
		return
	}
	if err := temp.Close(); err != nil {
		logError("Error closing temporary cache file: %v", err)
		return
	}
	filename := dc.cacheFile(key)
	lock := dc.lockForFile(filename)
	lock.Lock()
	err = os.Rename(tempName, filename)
	lock.Unlock()
	if err != nil {
		logError("Error committing cache file: %v", err)
	}
}

func (dc *DiskCache) lockForFile(filename string) *sync.Mutex {
	return &dc.locks[maphash.String(diskCacheLockSeed, filename)%uint64(len(dc.locks))]
}

// A stale read must not delete an entry that Set replaced in the meantime.
func (dc *DiskCache) removeIfUnchanged(filename string, previous []byte) {
	lock := dc.lockForFile(filename)
	lock.Lock()
	defer lock.Unlock()
	info, err := os.Stat(filename)
	if err != nil || !info.Mode().IsRegular() || info.Size() != int64(len(previous)) {
		return
	}
	current, err := os.ReadFile(filename)
	if err == nil && bytes.Equal(current, previous) {
		_ = os.Remove(filename)
	}
}

func configuredCacheTTL() time.Duration {
	const defaultTTL = 30 * time.Minute
	ttl, err := time.ParseDuration(config.CacheTTL)
	if err != nil || ttl <= 0 {
		return defaultTTL
	}
	return ttl
}

func (dc *DiskCache) Delete(key string) {
	os.Remove(dc.cacheFile(key))
}

func (dc *DiskCache) Clear() {
	entries, err := os.ReadDir(dc.dir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), ".json") {
			_ = os.Remove(filepath.Join(dc.dir, entry.Name()))
		}
	}
}

func (dc *DiskCache) Size() int {
	dir, err := os.Open(dc.dir)
	if err != nil {
		return 0
	}
	defer dir.Close()
	count := 0
	for {
		names, err := dir.Readdirnames(256)
		for _, name := range names {
			if strings.HasSuffix(name, ".json") {
				count++
			}
		}
		if err != nil {
			return count
		}
	}
}

var cacheStore Cache

// Rate limiter
const rateLimiterShardCount = 64

type RateLimiter struct {
	shards  [rateLimiterShardCount]rateLimiterShard
	limit   int
	now     func() time.Duration
	seed    maphash.Seed
	enabled bool
}

type rateLimiterShard struct {
	mu       sync.Mutex
	requests map[string]*rateWindow
}

type rateWindow struct {
	timestamps []time.Duration
	// next is the oldest timestamp and therefore the next slot replaced once
	// the bounded window reaches the configured request limit.
	next int
}

func NewRateLimiter(limit int) *RateLimiter {
	started := time.Now()
	rl := &RateLimiter{
		limit:   limit,
		now:     func() time.Duration { return time.Since(started) },
		enabled: config.EnableRateLimit && limit > 0,
	}
	if !rl.enabled {
		return rl
	}
	rl.seed = maphash.MakeSeed()
	for i := range rl.shards {
		rl.shards[i].requests = make(map[string]*rateWindow)
	}
	return rl
}

func (rl *RateLimiter) Allow(clientIP string) bool {
	if !rl.enabled {
		return true
	}

	now := rl.now()
	shard := rl.shard(clientIP)
	shard.mu.Lock()
	defer shard.mu.Unlock()

	window := shard.requests[clientIP]
	if window == nil {
		window = &rateWindow{timestamps: make([]time.Duration, 0, min(rl.limit, 64))}
		shard.requests[clientIP] = window
	}

	if len(window.timestamps) < rl.limit {
		window.timestamps = append(window.timestamps, now)
		return true
	}
	if now-window.timestamps[window.next] < time.Second {
		return false
	}

	window.timestamps[window.next] = now
	window.next = (window.next + 1) % rl.limit

	return true
}

// Cleanup removes stale entries from the rate limiter to prevent memory leaks.
func (rl *RateLimiter) Cleanup() {
	if !rl.enabled {
		return
	}
	now := rl.now()
	for i := range rl.shards {
		shard := &rl.shards[i]
		shard.mu.Lock()
		for ip, window := range shard.requests {
			if window == nil || len(window.timestamps) == 0 {
				delete(shard.requests, ip)
				continue
			}
			latest := len(window.timestamps) - 1
			if len(window.timestamps) == rl.limit {
				latest = (window.next + len(window.timestamps) - 1) % len(window.timestamps)
			}
			if now-window.timestamps[latest] >= time.Second {
				delete(shard.requests, ip)
			}
		}
		shard.mu.Unlock()
	}
}

func (rl *RateLimiter) shard(clientIP string) *rateLimiterShard {
	index := maphash.String(rl.seed, clientIP) & (rateLimiterShardCount - 1)
	return &rl.shards[index]
}

func (rl *RateLimiter) trackedClients() int {
	total := 0
	for i := range rl.shards {
		shard := &rl.shards[i]
		shard.mu.Lock()
		total += len(shard.requests)
		shard.mu.Unlock()
	}
	return total
}

func (rl *RateLimiter) windowSize(clientIP string) int {
	if !rl.enabled {
		return 0
	}
	shard := rl.shard(clientIP)
	shard.mu.Lock()
	defer shard.mu.Unlock()
	if window := shard.requests[clientIP]; window != nil {
		return len(window.timestamps)
	}
	return 0
}

var rateLimiter *RateLimiter

var errRequestBodyTooLarge = errors.New("request body too large")

func readRequestBody(r *http.Request, maxSize int64) ([]byte, error) {
	if r.Body == nil || r.Body == http.NoBody {
		if r.ContentLength > 0 {
			return nil, io.ErrUnexpectedEOF
		}
		return nil, nil
	}
	defer r.Body.Close()
	if maxSize > 0 && r.ContentLength > maxSize {
		return nil, errRequestBodyTooLarge
	}
	maxInt := int64(^uint(0) >> 1)
	if r.ContentLength > 0 && r.ContentLength <= maxInt {
		body := make([]byte, int(r.ContentLength))
		if _, err := io.ReadFull(r.Body, body); err != nil {
			if errors.Is(err, io.EOF) {
				return nil, io.ErrUnexpectedEOF
			}
			return nil, err
		}
		return body, nil
	}

	var reader io.Reader = r.Body
	if maxSize > 0 && maxSize < int64(1<<63-1) {
		reader = io.LimitReader(r.Body, maxSize+1)
	}
	body, err := io.ReadAll(reader)
	if err != nil {
		return nil, err
	}
	if maxSize > 0 && int64(len(body)) > maxSize {
		return nil, errRequestBodyTooLarge
	}
	return body, nil
}

const methodQuery = "QUERY"

func cacheLookupMethod(method string) (string, bool) {
	if method == http.MethodGet || method == http.MethodHead {
		return http.MethodGet, true
	}
	if method == methodQuery {
		return methodQuery, true
	}
	return "", false
}

func responseBodyAllowed(method string, status int) bool {
	if method == http.MethodHead {
		return false
	}
	return status >= 200 && status != http.StatusNoContent && status != http.StatusNotModified
}

func writeCachedResponse(w http.ResponseWriter, method string, resp *pb.HTTPResponse) {
	status := int(resp.Status)
	requestID := w.Header().Get("X-Request-ID")
	respHeaders := filterInternalHTTPHeaders(pb.HTTPHeaderFromProto(resp.Headers, resp.HeaderValues))
	appendVia(respHeaders)
	copyHTTPHeaders(w.Header(), respHeaders)
	if requestID != "" {
		w.Header().Set("X-Request-ID", requestID)
	}
	if method == http.MethodHead && respHeaders.Get("Content-Length") == "" && responseBodyAllowed(http.MethodGet, status) {
		w.Header().Set("Content-Length", strconv.Itoa(responseBodyLength(resp)))
	}
	w.WriteHeader(status)
	if responseBodyAllowed(method, status) {
		if respBody := pb.BodyBytesFromProto(resp.Body, resp.BodyBytes); len(respBody) > 0 {
			_, _ = w.Write(respBody)
		}
	}
}

// Count either wire representation without copying a legacy string body.
func responseBodyLength(resp *pb.HTTPResponse) int {
	if resp.BodyBytes != nil {
		return len(resp.BodyBytes)
	}
	return len(resp.Body)
}

// Reuse a matching immutable legacy string while the cache owns its byte copy.
// Peers may send mismatched representations or binary data, so verify both.
func cachedLegacyBody(resp *pb.HTTPResponse, body []byte) string {
	if len(resp.Body) == len(body) && bytes.Equal([]byte(resp.Body), body) && utf8.ValidString(resp.Body) {
		return resp.Body
	}
	return pb.BodyStringForLegacy(body)
}

// getCacheKey computes a key for caching.
func getCacheKey(method, authority, url string, headers http.Header, body []byte) string {
	type cacheHeader struct {
		name   string
		values []string
	}
	var headerStorage [16]cacheHeader
	cacheHeaders := headerStorage[:0]
	for key, values := range headers {
		if isVolatileCacheHeader(key) {
			continue
		}
		cacheHeaders = append(cacheHeaders, cacheHeader{name: key, values: values})
	}
	slices.SortFunc(cacheHeaders, func(a, b cacheHeader) int {
		if cmp := compareASCIIFold(a.name, b.name); cmp != 0 {
			return cmp
		}
		return strings.Compare(a.name, b.name)
	})

	var inputStorage [1024]byte
	input := inputStorage[:0]
	// Version the format so old disk entries cannot be mistaken for entries
	// keyed by all request header values. Lengths keep fields unambiguous.
	input = append(input, "harp-cache-v2"...)
	input = binary.AppendUvarint(input, uint64(len(method)))
	input = append(input, method...)
	input = binary.AppendUvarint(input, uint64(len(authority)))
	input = append(input, authority...)
	input = binary.AppendUvarint(input, uint64(len(url)))
	input = append(input, url...)
	input = binary.AppendUvarint(input, uint64(len(cacheHeaders)))
	for _, header := range cacheHeaders {
		input = binary.AppendUvarint(input, uint64(len(header.name)))
		for i := range header.name {
			input = append(input, lowerASCII(header.name[i]))
		}
		input = binary.AppendUvarint(input, uint64(len(header.values)))
		for _, value := range header.values {
			input = binary.AppendUvarint(input, uint64(len(value)))
			input = append(input, value...)
		}
	}
	var sum [sha256.Size]byte
	if len(body) == 0 {
		sum = sha256.Sum256(input)
	} else {
		// Hash bodies separately so large cacheable GET bodies are not copied
		// into a temporary buffer just to construct the cache key.
		h := sha256.New()
		_, _ = h.Write(input)
		_, _ = h.Write(body)
		h.Sum(sum[:0])
	}
	var encoded [sha256.Size * 2]byte
	hex.Encode(encoded[:], sum[:])
	return string(encoded[:])
}

// cacheRequestPolicy is deliberately conservative: entries have a configured
// TTL, but do not retain the origin age needed to honor freshness directives.
func cacheRequestPolicy(headers http.Header, forwardHeaders http.Header) (eligible, onlyIfCached bool) {
	eligible = true
	for name, values := range headers {
		switch {
		case strings.EqualFold(name, "Cookie"), strings.EqualFold(name, "Cookie2"),
			strings.EqualFold(name, "Range"), len(name) >= 3 && strings.EqualFold(name[:3], "If-"):
			eligible = false
		case strings.EqualFold(name, "Cache-Control"):
			for _, value := range values {
				for _, directive := range strings.Split(value, ",") {
					name, _, _ := strings.Cut(strings.TrimSpace(directive), "=")
					name = strings.TrimSpace(name)
					if strings.EqualFold(name, "only-if-cached") {
						onlyIfCached = true
					} else if name != "" {
						eligible = false
					}
				}
			}
		case strings.EqualFold(name, "Pragma"):
			eligible = false
		}
	}
	for name := range forwardHeaders {
		// Noncanonical duplicate names could be merged in map iteration order
		// when forwarded, so their effective value order is not stable.
		if strings.EqualFold(name, "Authorization") || http.CanonicalHeaderKey(name) != name {
			eligible = false
		}
	}
	return eligible, onlyIfCached
}

func cacheResponseEligible(resp *pb.HTTPResponse) bool {
	if resp.Status != http.StatusOK {
		return false
	}
	// Check both wire forms directly: duplicate or empty header entries may
	// otherwise hide a restriction when the HTTP headers are reconstructed.
	for _, header := range resp.HeaderValues {
		if header != nil && !cacheResponseHeaderEligible(header.Name, header.Values) {
			return false
		}
	}
	for name, value := range resp.Headers {
		if !cacheResponseHeaderEligible(name, []string{value}) {
			return false
		}
	}
	return true
}

func cacheResponseHeaderEligible(name string, values []string) bool {
	switch {
	case strings.EqualFold(name, "Set-Cookie"), strings.EqualFold(name, "Set-Cookie2"),
		strings.EqualFold(name, "Pragma"), strings.EqualFold(name, "Expires"),
		strings.EqualFold(name, "Age"), strings.EqualFold(name, "Content-Range"):
		return false
	case strings.EqualFold(name, "Cache-Control"):
		for _, value := range values {
			for _, directive := range strings.Split(value, ",") {
				name, _, hasValue := strings.Cut(strings.TrimSpace(directive), "=")
				switch strings.ToLower(strings.TrimSpace(name)) {
				case "", "public", "no-transform", "immutable":
					// These do not require an age or revalidation policy.
					if hasValue {
						return false
					}
				default:
					return false
				}
			}
		}
	case strings.EqualFold(name, "Vary"):
		for _, value := range values {
			for _, field := range strings.Split(value, ",") {
				field = strings.TrimSpace(field)
				// The tracing span is injected after lookup, so the forwarded
				// trace context can differ from the context used in the key.
				if field == "*" || isVolatileCacheHeader(field) || strings.EqualFold(field, "traceparent") || strings.EqualFold(field, "tracestate") {
					return false
				}
			}
		}
	}
	return true
}

// isVolatileCacheHeader identifies request metadata excluded from cache keys.
// Responses that vary on any of these fields are not stored.
func isVolatileCacheHeader(name string) bool {
	switch len(name) {
	case len("Via"):
		return strings.EqualFold(name, "Via")
	case len("Forwarded"):
		return strings.EqualFold(name, "Forwarded")
	case len("Pragma"):
		return strings.EqualFold(name, "Pragma")
	case len("Cache-Control"):
		return strings.EqualFold(name, "Cache-Control")
	case len("X-Request-ID"):
		return strings.EqualFold(name, "X-Request-ID")
	case len("X-Forwarded-For"):
		return strings.EqualFold(name, "X-Forwarded-For")
	default:
		return false
	}
}

func compareASCIIFold(a, b string) int {
	length := min(len(a), len(b))
	for i := 0; i < length; i++ {
		ac := lowerASCII(a[i])
		bc := lowerASCII(b[i])
		if ac < bc {
			return -1
		}
		if ac > bc {
			return 1
		}
	}
	return len(a) - len(b)
}

func lowerASCII(char byte) byte {
	if char >= 'A' && char <= 'Z' {
		return char + ('a' - 'A')
	}
	return char
}

// --- Global registries for backends and pending responses ---
type backendConn struct {
	protocolVersion          uint32
	supportsHTTPTrailers     bool
	supportsStreamingUploads bool
	capabilities             []string
	lease                    *serviceLease
	weight                   uint32
	maxInflight              int64
	unready                  atomic.Bool
	draining                 atomic.Bool
	id                       string
	nodeID                   string
	name                     string
	connectedAt              time.Time
	lastActivity             atomic.Int64
	bytesSent                atomic.Int64
	bytesReceived            atomic.Int64
	stream                   pb.HarpService_ProxyServer
	routes                   []registeredRoute
	mu                       sync.Mutex // protects stream writes
	failed                   atomic.Bool
	inflight                 atomic.Int64
}

type backendPool struct {
	balancingMu     sync.Mutex
	weightedCurrent map[*backendConn]int64
	managed         bool
	route           registeredRoute
	conns           []*backendConn
	next            uint64
}

type registeredRoute struct {
	methods       []string
	name          string
	pattern       *regexp.Regexp // legacy combined domain+path pattern
	domainPattern *regexp.Regexp
	domain        string
	path          string
	username      string
	password      string
	metrics       *routeMetrics
}

type routeSnapshot struct {
	Version   uint32   `json:"version"`
	Mode      string   `json:"mode"`
	ID        string   `json:"id"`
	Methods   []string `json:"methods,omitempty"`
	Name      string   `json:"name"`
	Domain    string   `json:"domain"`
	Path      string   `json:"path"`
	Protected bool     `json:"protected"`
	Backends  int      `json:"backends"`
}

type cachedRouteSnapshot struct {
	generation uint64
	routes     []routeSnapshot
}

type memoryStatsSnapshot struct {
	Alloc      uint64 `json:"alloc"`
	TotalAlloc uint64 `json:"total_alloc"`
	Sys        uint64 `json:"sys"`
	NumGC      uint32 `json:"num_gc"`
}

type monitoringRuntimeSnapshot struct {
	captured  time.Time
	memory    memoryStatsSnapshot
	scheduler map[string]uint64
}

type metricsResponse struct {
	RequestsTotal      int64               `json:"requests_total"`
	CacheHits          int64               `json:"cache_hits"`
	CacheMisses        int64               `json:"cache_misses"`
	BackendErrors      int64               `json:"backend_errors"`
	ActiveConnections  int64               `json:"active_connections"`
	BackendsRegistered int64               `json:"backends_registered"`
	RateLimited        int64               `json:"rate_limited"`
	InflightRequests   int64               `json:"inflight_requests"`
	ActiveWebSockets   int64               `json:"active_websockets"`
	ActiveStreams      int64               `json:"active_streams"`
	MemoryStats        memoryStatsSnapshot `json:"memory_stats"`
	RuntimeScheduler   map[string]uint64   `json:"runtime_scheduler"`
	RouteRequests      map[string]int64    `json:"route_requests"`
	RequestDurationMS  map[string]int64    `json:"request_duration_ms"`
	CacheStats         *cacheStatsSnapshot `json:"cache_stats,omitempty"`
}

type cacheStatsSnapshot struct {
	Size int `json:"size"`
}

type adminProxySnapshot struct {
	GRPCPort                string `json:"grpcPort"`
	HTTPPort                string `json:"httpPort"`
	CompatibilityMode       string `json:"compatibilityMode,omitempty"`
	CacheEnabled            bool   `json:"cacheEnabled"`
	CacheType               string `json:"cacheType"`
	RateLimit               bool   `json:"rateLimit"`
	MaxConcurrent           int    `json:"maxConcurrent"`
	MaxConcurrentWebSockets int    `json:"maxConcurrentWebSockets"`
	LoadBalancingStrategy   string `json:"loadBalancingStrategy"`
}

type adminSecuritySnapshot struct {
	Path              string   `json:"path"`
	AuthRequired      bool     `json:"authRequired"`
	NetworkRestricted bool     `json:"networkRestricted"`
	AllowedCIDRs      []string `json:"allowedCIDRs"`
}

type adminCounterSnapshot struct {
	RequestsTotal      int64 `json:"requestsTotal"`
	CacheHits          int64 `json:"cacheHits"`
	CacheMisses        int64 `json:"cacheMisses"`
	BackendErrors      int64 `json:"backendErrors"`
	ActiveConnections  int64 `json:"activeConnections"`
	BackendsRegistered int64 `json:"backendsRegistered"`
	RateLimited        int64 `json:"rateLimited"`
	InflightRequests   int64 `json:"inflightRequests"`
	ActiveWebSockets   int64 `json:"activeWebSockets"`
	ActiveStreams      int64 `json:"activeStreams"`
	CacheSize          int   `json:"cacheSize"`
}

type adminStatusResponse struct {
	Connections      []connectionSnapshot  `json:"connections"`
	Nodes            []nodeSnapshot        `json:"nodes"`
	Status           string                `json:"status"`
	Uptime           float64               `json:"uptime"`
	Proxy            adminProxySnapshot    `json:"proxy"`
	Admin            adminSecuritySnapshot `json:"admin"`
	Routes           []routeSnapshot       `json:"routes"`
	Counters         adminCounterSnapshot  `json:"counters"`
	RuntimeScheduler map[string]uint64     `json:"runtimeScheduler"`
}

const pendingStoreShardCount = 64

type shardedStore[V any] struct {
	shards [pendingStoreShardCount]shardedStoreShard[V]
	seed   maphash.Seed
}

type shardedStoreShard[V any] struct {
	mu    sync.RWMutex
	items map[string]V
}

func newShardedStore[V any]() *shardedStore[V] {
	store := &shardedStore[V]{seed: maphash.MakeSeed()}
	for i := range store.shards {
		store.shards[i].items = make(map[string]V)
	}
	return store
}

func (s *shardedStore[V]) Set(key string, value V) {
	shard := s.shard(key)
	shard.mu.Lock()
	shard.items[key] = value
	shard.mu.Unlock()
}

func (s *shardedStore[V]) Get(key string) (V, bool) {
	shard := s.shard(key)
	shard.mu.RLock()
	value, ok := shard.items[key]
	shard.mu.RUnlock()
	return value, ok
}

func (s *shardedStore[V]) Delete(key string) {
	shard := s.shard(key)
	shard.mu.Lock()
	delete(shard.items, key)
	shard.mu.Unlock()
}

func (s *shardedStore[V]) shard(key string) *shardedStoreShard[V] {
	index := maphash.String(s.seed, key) & (pendingStoreShardCount - 1)
	return &s.shards[index]
}

var (
	backendsMu backendRegistryMutex
	// Map route key to a pool of backend connections serving that route.
	backends            = make(map[string]*backendPool)
	backendIndex        []*backendPool
	backendPathIndex    = make(map[string][]*backendPool)
	backendIndexedPools int
	// Pending responses keyed by request ID.
	pendingResponses        = newShardedStore[*pendingHTTPResponse]()
	pendingUploads          = newShardedStore[*pendingUpload]()
	pendingWebSockets       = newShardedStore[*proxyWebSocketTunnel]()
	startTime               time.Time
	requestSem              chan struct{}
	websocketSem            chan struct{}
	servers                 runningServerRegistry
	shuttingDown            atomic.Bool
	routeSnapshotGeneration atomic.Uint64
	routeSnapshotCache      atomic.Pointer[cachedRouteSnapshot]
	runtimeSnapshotCache    atomic.Pointer[monitoringRuntimeSnapshot]
	runtimeSnapshotMu       sync.Mutex
	adminPageCache          atomic.Pointer[cachedAdminPage]
)

type cachedAdminPage struct {
	path string
	html string
}

const runtimeSnapshotTTL = time.Second

type runningServerRegistry struct {
	mu    sync.Mutex
	http  []*http.Server
	http3 []*http3.Server
	grpc  []*grpc.Server
}

const (
	// Small burst buffer for streamed chunks to reduce head-of-line blocking
	// on backend receive loops while keeping per-request memory bounded.
	responseChannelBufferSize = 8
	// Allocated only when a streaming response outpaces its client.
	responseBurstBufferSize  = 32
	responseBurstBufferBytes = 8 << 20
)

func healthSnapshot(status, check string) map[string]interface{} {
	backendsMu.RLock()
	backendCount := len(backends)
	backendsMu.RUnlock()

	uptime := 0.0
	if !startTime.IsZero() {
		uptime = time.Since(startTime).Seconds()
	}

	return map[string]interface{}{
		"status":    status,
		"check":     check,
		"timestamp": time.Now().Unix(),
		"backends":  backendCount,
		"uptime":    uptime,
	}
}

func writeHealthJSON(w http.ResponseWriter, statusCode int, payload map[string]interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(statusCode)
	if err := json.NewEncoder(w).Encode(payload); err != nil {
		logError("Error writing health response: %v", err)
	}
}

// Health check endpoint kept for backwards compatibility.
func healthCheckHandler(w http.ResponseWriter, r *http.Request) {
	writeHealthJSON(w, http.StatusOK, healthSnapshot("healthy", "healthz"))
}

func livezHandler(w http.ResponseWriter, r *http.Request) {
	writeHealthJSON(w, http.StatusOK, healthSnapshot("alive", "livez"))
}

func readyzHandler(w http.ResponseWriter, r *http.Request) {
	if startTime.IsZero() {
		writeHealthJSON(w, http.StatusServiceUnavailable, healthSnapshot("not_ready", "readyz"))
		return
	}
	writeHealthJSON(w, http.StatusOK, healthSnapshot("ready", "readyz"))
}

func registerHealthHandlers(mux *http.ServeMux) {
	if !config.EnableHealthCheck {
		return
	}
	healthPath := config.HealthCheckPath
	if healthPath == "" {
		healthPath = "/health"
	}
	mux.HandleFunc(healthPath, healthCheckHandler)
	if healthPath != "/healthz" {
		mux.HandleFunc("/healthz", healthCheckHandler)
	}
	mux.HandleFunc("/livez", livezHandler)
	mux.HandleFunc("/readyz", readyzHandler)
}

func registeredRoutesSnapshot() []routeSnapshot {
	generation := routeSnapshotGeneration.Load()
	if cached := routeSnapshotCache.Load(); cached != nil && cached.generation == generation {
		return cached.routes
	}

	backendsMu.RLock()
	cacheable := backendIndexedPools == len(backends)
	generation = routeSnapshotGeneration.Load()
	routes := make([]routeSnapshot, 0, len(backends))
	for _, pool := range backends {
		route := pool.route
		routes = append(routes, routeSnapshot{
			Version:   pb.ServiceProtocolVersion,
			Mode:      "http",
			ID:        serviceID(route.domain, route.path),
			Methods:   route.methods,
			Name:      route.name,
			Domain:    route.domain,
			Path:      route.path,
			Protected: route.password != "",
			Backends:  len(pool.conns),
		})
	}
	backendsMu.RUnlock()
	slices.SortFunc(routes, func(a, b routeSnapshot) int {
		if cmp := strings.Compare(a.Domain, b.Domain); cmp != 0 {
			return cmp
		}
		return strings.Compare(a.Path, b.Path)
	})
	if cacheable {
		routeSnapshotCache.Store(&cachedRouteSnapshot{generation: generation, routes: routes})
	}
	return routes
}

// Metrics endpoint
func metricsHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	runtimeStats := currentMonitoringRuntimeSnapshot()
	stats := metricsResponse{
		RequestsTotal:      metrics.RequestsTotal.Value(),
		CacheHits:          metrics.CacheHits.Value(),
		CacheMisses:        metrics.CacheMisses.Value(),
		BackendErrors:      metrics.BackendErrors.Value(),
		ActiveConnections:  metrics.ActiveConnections.Value(),
		BackendsRegistered: metrics.BackendsRegistered.Value(),
		RateLimited:        metrics.RateLimited.Value(),
		InflightRequests:   metrics.InflightRequests.Value(),
		ActiveWebSockets:   metrics.ActiveWebSockets.Value(),
		ActiveStreams:      metrics.ActiveStreams.Value(),
		MemoryStats:        runtimeStats.memory,
		RuntimeScheduler:   runtimeStats.scheduler,
		RouteRequests:      expvarIntMapSnapshot(metrics.RouteRequests),
		RequestDurationMS:  expvarIntMapSnapshot(metrics.RequestDuration),
	}

	if cacheStore != nil {
		stats.CacheStats = &cacheStatsSnapshot{Size: cacheStore.Size()}
	}

	if r.Method == http.MethodGet {
		if err := json.NewEncoder(w).Encode(stats); err != nil {
			logError("Error writing metrics response: %v", err)
		}
	}
}

func adminStatusHandler(w http.ResponseWriter, r *http.Request) {
	if !requireAdminAccess(w, r) {
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")

	var cacheSize int
	if cacheStore != nil {
		cacheSize = cacheStore.Size()
	}

	runtimeStats := currentMonitoringRuntimeSnapshot()
	resp := adminStatusResponse{
		Connections: connectionSnapshots(),
		Nodes:       nodeSnapshots(),
		Status:      "healthy",
		Uptime:      time.Since(startTime).Seconds(),
		Proxy: adminProxySnapshot{
			GRPCPort:                config.GRPCPort,
			HTTPPort:                config.HTTPPort,
			CompatibilityMode:       config.CompatibilityMode,
			CacheEnabled:            config.EnableCache,
			CacheType:               config.CacheType,
			RateLimit:               config.EnableRateLimit,
			MaxConcurrent:           config.MaxConcurrentRequests,
			MaxConcurrentWebSockets: config.MaxConcurrentWebSockets,
			LoadBalancingStrategy:   config.LoadBalancingStrategy,
		},
		Admin: adminSecuritySnapshot{
			Path:              adminPath(),
			AuthRequired:      !config.AdminInsecureSkipAuth,
			NetworkRestricted: len(adminAllowedPrefixes) > 0,
			AllowedCIDRs:      config.AdminAllowedCIDRs,
		},
		Routes: registeredRoutesSnapshot(),
		Counters: adminCounterSnapshot{
			RequestsTotal:      metrics.RequestsTotal.Value(),
			CacheHits:          metrics.CacheHits.Value(),
			CacheMisses:        metrics.CacheMisses.Value(),
			BackendErrors:      metrics.BackendErrors.Value(),
			ActiveConnections:  metrics.ActiveConnections.Value(),
			BackendsRegistered: metrics.BackendsRegistered.Value(),
			RateLimited:        metrics.RateLimited.Value(),
			InflightRequests:   metrics.InflightRequests.Value(),
			ActiveWebSockets:   metrics.ActiveWebSockets.Value(),
			ActiveStreams:      metrics.ActiveStreams.Value(),
			CacheSize:          cacheSize,
		},
		RuntimeScheduler: runtimeStats.scheduler,
	}
	if r.Method == http.MethodGet {
		if err := json.NewEncoder(w).Encode(resp); err != nil {
			logError("Error writing admin status: %v", err)
		}
	}
}

func adminUIHandler(w http.ResponseWriter, r *http.Request) {
	if !requireAdminAccess(w, r) {
		return
	}
	path := adminPath()
	if r.URL.Path != path && r.URL.Path != path+"/" {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "private, max-age=300")
	w.Header().Set("Content-Security-Policy", "default-src 'self'; script-src 'unsafe-inline'; style-src 'unsafe-inline'; connect-src 'self'")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if r.Method == http.MethodGet {
		_, _ = io.WriteString(w, adminHTML(path))
	}
}

func requireAdminAccess(w http.ResponseWriter, r *http.Request) bool {
	if !adminClientAllowed(r) {
		http.Error(w, "Forbidden", http.StatusForbidden)
		return false
	}
	if config.AdminInsecureSkipAuth {
		return true
	}
	if config.AdminPassword == "" {
		http.Error(w, "Admin authentication is not configured", http.StatusForbidden)
		return false
	}
	return requireBasicAuth(w, r, adminUsername(), config.AdminPassword, "HARP Admin")
}

func adminClientAllowed(r *http.Request) bool {
	if len(adminAllowedPrefixes) == 0 {
		return true
	}
	clientIP := clientIPFromRemoteAddr(r.RemoteAddr)
	addr, err := netip.ParseAddr(clientIP)
	if err != nil {
		return false
	}
	for _, prefix := range adminAllowedPrefixes {
		if prefix.Contains(addr) {
			return true
		}
	}
	return false
}

func adminHTML(path string) string {
	if cached := adminPageCache.Load(); cached != nil && cached.path == path {
		return cached.html
	}
	page := strings.ReplaceAll(adminHTMLTemplate, "__ADMIN_API__", path+"/api/status")
	adminPageCache.Store(&cachedAdminPage{path: path, html: page})
	return page
}

func adminPath() string {
	path := config.AdminPath
	if path == "" {
		path = "/admin"
	}
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	path = strings.TrimRight(path, "/")
	if path == "" {
		return "/admin"
	}
	return path
}

func adminUsername() string {
	if config.AdminUsername == "" {
		return "admin"
	}
	return config.AdminUsername
}

func registerAdminHandlers(mux *http.ServeMux) {
	if !config.EnableAdminUI {
		return
	}
	path := adminPath()
	mux.HandleFunc(path, adminUIHandler)
	mux.HandleFunc(path+"/", adminUIHandler)
	mux.HandleFunc(path+"/api/status", adminStatusHandler)
	mux.HandleFunc(path+"/api/services/", adminDeleteServiceHandler)
}

//go:embed admin.html
var adminHTMLTemplate string

func runtimeMetricSnapshot(names []string) map[string]uint64 {
	samples := make([]runtimemetrics.Sample, len(names))
	for i, name := range names {
		samples[i].Name = name
	}
	runtimemetrics.Read(samples)

	out := make(map[string]uint64, len(samples))
	for _, sample := range samples {
		if sample.Value.Kind() == runtimemetrics.KindUint64 {
			out[sample.Name] = sample.Value.Uint64()
		}
	}
	return out
}

func currentMonitoringRuntimeSnapshot() *monitoringRuntimeSnapshot {
	now := time.Now()
	if cached := runtimeSnapshotCache.Load(); cached != nil && now.Sub(cached.captured) < runtimeSnapshotTTL {
		return cached
	}

	runtimeSnapshotMu.Lock()
	defer runtimeSnapshotMu.Unlock()
	if cached := runtimeSnapshotCache.Load(); cached != nil && now.Sub(cached.captured) < runtimeSnapshotTTL {
		return cached
	}

	var memStats runtime.MemStats
	runtime.ReadMemStats(&memStats)
	snapshot := &monitoringRuntimeSnapshot{
		captured: now,
		memory: memoryStatsSnapshot{
			Alloc:      memStats.Alloc,
			TotalAlloc: memStats.TotalAlloc,
			Sys:        memStats.Sys,
			NumGC:      memStats.NumGC,
		},
		scheduler: runtimeMetricSnapshot(schedulerMetricNames),
	}
	runtimeSnapshotCache.Store(snapshot)
	return snapshot
}

func expvarIntMapSnapshot(values *expvar.Map) map[string]int64 {
	if values == nil {
		return nil
	}
	out := make(map[string]int64)
	values.Do(func(entry expvar.KeyValue) {
		switch value := entry.Value.(type) {
		case *expvar.Int:
			out[entry.Key] = value.Value()
		case expvar.Func:
			if integer, ok := value.Value().(int64); ok {
				out[entry.Key] = integer
			}
		}
	})
	return out
}

// --- gRPC Service Implementation ---
type harpService struct {
	pb.UnimplementedHarpServiceServer
}

func (s *harpService) Proxy(stream pb.HarpService_ProxyServer) error {
	reg, node, policy, err := authenticateRegistration(stream)
	if err != nil {
		logError("Error receiving registration: %v", err)
		return err
	}
	rules := make(map[*pb.Route]compiledAllowedRegistrationRule)

	// Check each route against allowedRegistration rules.
	allowedRoutes := []*pb.Route{}
	for _, r := range reg.Routes {
		if r == nil {
			continue
		}
		rule, ok := allowedRegistrationFor(r.Path, reg.Key)
		if node != nil {
			rule, ok = policy.authorize(*node, effectiveDomain(reg, r), r.Path)
		}
		if ok {
			allowedRoutes = append(allowedRoutes, r)
			rules[r] = rule
		}
	}
	if len(allowedRoutes) == 0 {
		logWarn("Rejected registration from %s: no allowed routes", reg.Name)
		return fmt.Errorf("authentication failed: no allowed routes")
	}
	reg.Routes = allowedRoutes
	logInfo("Accepted registration from backend: %s (routes: %d)", reg.Name, len(reg.Routes))

	// Create backend connection.
	conn := &backendConn{stream: stream, id: uuid.New().String(), name: reg.Name, connectedAt: time.Now(), supportsHTTPTrailers: reg.SupportsHttpTrailers, supportsStreamingUploads: reg.SupportsStreamingUploads}
	registrationResult, err := negotiateServices(reg, conn)
	if err != nil {
		return err
	}
	conn.lastActivity.Store(time.Now().UnixNano())
	conn.failed.Store(true) // selectable only after registration is acknowledged
	if node != nil {
		conn.nodeID = node.ID
	}
	defer func() {
		conn.failed.Store(true)
		backendsMu.Lock()
		for _, route := range conn.routes {
			removeBackendFromPool(backendKey(route.domain, route.path), conn)
		}
		backendsMu.Unlock()
	}()
	accepted := []*pb.Route{}
	for _, r := range reg.Routes {
		routeDomain := r.Domain
		if routeDomain == "" {
			routeDomain = reg.Domain
		}
		var pattern, domainPattern *regexp.Regexp
		var err error
		if legacyCompatibilityEnabled() {
			// HARP v1 treated the concatenated domain and path as one regexp.
			pattern, err = regexp.Compile(routeDomain + r.Path)
		} else {
			domainPattern, err = regexp.Compile("^(?:" + routeDomain + ")$")
		}
		if err != nil {
			logError("Error compiling route %s: %v", r.Path, err)
			continue
		}
		authRule := rules[r]
		route := registeredRoute{
			methods:       authRule.methods,
			name:          r.Name,
			pattern:       pattern,
			domainPattern: domainPattern,
			domain:        routeDomain,
			path:          r.Path,
			username:      authRule.username,
			password:      authRule.password,
			metrics:       metrics.routeMetricsFor(r.Path),
		}
		backendsMu.Lock()
		added := addBackendToPool(backendKey(routeDomain, r.Path), route, conn)
		backendsMu.Unlock()
		if !added {
			logWarn("Route pool is full for %s%s (limit: %d)", routeDomain, r.Path, config.ConnectionPoolSize)
			continue
		}
		conn.routes = append(conn.routes, route)
		accepted = append(accepted, r)
		registrationResult.Services = append(registrationResult.Services, serviceDescriptor(r, routeDomain))
		logDebug("Registered route: %s%s", routeDomain, r.Path)
	}
	if len(conn.routes) == 0 {
		return fmt.Errorf("no route capacity available")
	}
	registrationResult.Routes = accepted
	if node != nil || conn.protocolVersion > 0 {
		if err := stream.Send(&pb.ServerMessage{Payload: &pb.ServerMessage_RegistrationResult{RegistrationResult: registrationResult}}); err != nil {
			return err
		}
	}
	conn.failed.Store(false)

	metrics.BackendsRegistered.Add(1)
	defer metrics.BackendsRegistered.Add(-1)
	metrics.ActiveConnections.Add(1)
	defer metrics.ActiveConnections.Add(-1)

	// Launch a goroutine to receive HTTP responses from the backend.
	receivedDone := make(chan struct{})
	go func() {
		defer close(receivedDone)
		for {
			clientMsg, err := stream.Recv()
			if err != nil {
				logWarn("Backend %s disconnected: %v", reg.Name, err)
				conn.failed.Store(true)
				return
			}
			conn.lastActivity.Store(time.Now().UnixNano())
			conn.bytesReceived.Add(int64(proto.Size(clientMsg)))
			if control := clientMsg.GetHttpUploadControl(); control != nil {
				if upload, ok := pendingUploads.Get(control.RequestId); ok && upload.conn == conn {
					if control.Cancel {
						upload.cancel()
					} else {
						upload.credit()
					}
				}
				continue
			}
			if renewal := clientMsg.GetLeaseRenewal(); renewal != nil {
				result, err := conn.renewLease(renewal, time.Now())
				if err != nil {
					conn.failed.Store(true)
					return
				}
				if err := sendBackendMessage(conn, &pb.ServerMessage{Payload: &pb.ServerMessage_LeaseResult{LeaseResult: result}}); err != nil {
					conn.failed.Store(true)
					return
				}
				continue
			}
			httpResp := clientMsg.GetHttpResponse()
			if httpResp == nil {
				wsData := clientMsg.GetWebsocketData()
				if wsData == nil {
					continue
				}
				tunnel, ok := pendingWebSockets.Get(wsData.RequestId)
				if ok {
					deliverPendingWebSocket(stream.Context(), wsData, tunnel)
				} else {
					logDebug("No pending WebSocket for request ID %s", wsData.RequestId)
				}
				continue
			}
			ch, ok := pendingResponses.Get(httpResp.RequestId)
			if ok {
				deliverPendingResponse(stream.Context(), httpResp, ch)
			} else {
				logDebug("No pending request for response ID %s", httpResp.RequestId)
			}
		}
	}()

	if node != nil || conn.lease != nil {
		ticker := time.NewTicker(250 * time.Millisecond)
		defer ticker.Stop()
		lastPolicyCheck := time.Now()
		for {
			select {
			case <-receivedDone:
				return nil
			case <-stream.Context().Done():
				return nil
			case <-ticker.C:
				if err := conn.leaseExpired(time.Now()); err != nil {
					conn.failed.Store(true)
					return err
				}
				if node == nil || time.Since(lastPolicyCheck) < time.Second {
					continue
				}
				lastPolicyCheck = time.Now()
				current, err := readIdentityPolicy(config)
				n, ok := current.node(node.ID, reg.PublicKey, time.Now())
				valid := err == nil && ok
				for _, route := range conn.routes {
					rule, allowed := current.authorize(n, route.domain, route.path)
					valid = valid && allowed && rule.username == route.username && rule.password == route.password && slices.Equal(rule.methods, route.methods)
				}
				if !valid {
					conn.failed.Store(true)
					return fmt.Errorf("identity or publication policy changed; reconnect required")
				}
			}
		}
	}
	select {
	case <-stream.Context().Done():
	case <-receivedDone:
	}
	logInfo("gRPC stream closed for backend: %s", reg.Name)
	return nil
}

func backendKey(domain, path string) string {
	return domain + "\x00" + path
}

func addBackendToPool(key string, route registeredRoute, conn *backendConn) bool {
	pool, ok := backends[key]
	if !ok {
		limit := config.MaxServices
		if limit == 0 {
			limit = 10000
		}
		if conn.protocolVersion > 0 && len(backends) >= limit {
			return false
		}
		pool = &backendPool{
			managed: conn.protocolVersion > 0,
			route:   route,
			conns:   []*backendConn{conn},
		}
		backends[key] = pool
		backendIndex = append(backendIndex, pool)
		sortBackendIndex(backendIndex)
		if route.pattern == nil {
			backendPathIndex[route.path] = append(backendPathIndex[route.path], pool)
			backendIndexedPools++
		}
		routeSnapshotGeneration.Add(1)
		return true
	}
	// Identity-backed replicas may only join a pool with the same access policy.
	if len(pool.conns) == 0 {
		pool.route = route
	} else if conn.nodeID != "" || pool.conns[0].nodeID != "" || conn.protocolVersion > 0 || pool.managed {
		if route.username != pool.route.username || route.password != pool.route.password || !slices.Equal(route.methods, pool.route.methods) {
			return false
		}
	}
	for _, existing := range pool.conns {
		if existing == conn {
			return true
		}
	}
	if limit := backendConnectionPoolLimit(); limit > 0 && len(pool.conns) >= limit {
		return false
	}
	pool.conns = append(pool.conns, conn)
	pool.managed = pool.managed || conn.protocolVersion > 0
	routeSnapshotGeneration.Add(1)
	return true
}

func removeBackendFromPool(key string, conn *backendConn) {
	pool, ok := backends[key]
	if !ok {
		return
	}
	for i, existing := range pool.conns {
		if existing == conn {
			pool.conns = slices.Delete(pool.conns, i, i+1)
			pool.balancingMu.Lock()
			delete(pool.weightedCurrent, conn)
			pool.balancingMu.Unlock()
			routeSnapshotGeneration.Add(1)
			break
		}
	}
	if len(pool.conns) == 0 {
		if pool.managed {
			return
		} // service resource survives loss of its last endpoint
		delete(backends, key)
		for i, indexedPool := range backendIndex {
			if indexedPool == pool {
				copy(backendIndex[i:], backendIndex[i+1:])
				backendIndex[len(backendIndex)-1] = nil
				backendIndex = backendIndex[:len(backendIndex)-1]
				break
			}
		}
		pathPools := backendPathIndex[pool.route.path]
		for i, indexedPool := range pathPools {
			if indexedPool == pool {
				copy(pathPools[i:], pathPools[i+1:])
				pathPools[len(pathPools)-1] = nil
				pathPools = pathPools[:len(pathPools)-1]
				backendIndexedPools--
				break
			}
		}
		if len(pathPools) == 0 {
			delete(backendPathIndex, pool.route.path)
		} else {
			backendPathIndex[pool.route.path] = pathPools
		}
	}
}

func sortBackendIndex(pools []*backendPool) {
	slices.SortStableFunc(pools, func(a, b *backendPool) int {
		return len(b.route.path) - len(a.route.path)
	})
}

func compileAllowedRegistrationRules(rules []AllowedRegistrationRule) ([]compiledAllowedRegistrationRule, error) {
	compiled := make([]compiledAllowedRegistrationRule, 0, len(rules))
	for _, rule := range rules {
		pattern, err := regexp.Compile(rule.Route)
		if err != nil {
			return nil, fmt.Errorf("invalid regex in allowedRegistration route %q: %w", rule.Route, err)
		}
		compiled = append(compiled, compiledAllowedRegistrationRule{
			pattern:  pattern,
			route:    rule.Route,
			key:      rule.Key,
			username: rule.Username,
			password: rule.Password,
		})
	}
	slices.SortStableFunc(compiled, func(a, b compiledAllowedRegistrationRule) int {
		return len(b.route) - len(a.route)
	})
	return compiled, nil
}

func allowedRegistrationFor(path, key string) (compiledAllowedRegistrationRule, bool) {
	rules := allowedRegistrationRules
	if len(rules) == 0 && len(config.AllowedRegistration) > 0 {
		var err error
		rules, err = compileAllowedRegistrationRules(config.AllowedRegistration)
		if err != nil {
			logError("Error compiling allowed registration rules: %v", err)
			return compiledAllowedRegistrationRule{}, false
		}
	}
	for _, rule := range rules {
		if key == rule.key && rule.pattern.MatchString(path) {
			return rule, true
		}
	}
	return compiledAllowedRegistrationRule{}, false
}

func isRegistrationAllowed(path, key string) bool {
	_, ok := allowedRegistrationFor(path, key)
	return ok
}

type pendingHTTPResponse struct {
	ch           chan *pb.HTTPResponse
	done         chan struct{}
	overflow     chan struct{}
	overflowOnce sync.Once
	mu           sync.Mutex
	backlog      chan *pb.HTTPResponse
	backlogBytes atomic.Int64
}

func deliverPendingResponse(ctx context.Context, resp *pb.HTTPResponse, pending *pendingHTTPResponse) bool {
	pending.mu.Lock()
	defer pending.mu.Unlock()
	select {
	case <-pending.overflow:
		return false
	default:
	}
	if pending.backlog != nil {
		return pending.enqueueBacklog(ctx, resp)
	}
	select {
	case pending.ch <- resp:
		return true
	case <-pending.done:
		return false
	case <-ctx.Done():
		return false
	default:
		if responseHeaderEnabled(resp, pb.StreamHeader) && pending.done != nil && pending.overflow != nil {
			pending.backlog = make(chan *pb.HTTPResponse, responseBurstBufferSize)
			if !pending.enqueueBacklog(ctx, resp) {
				return false
			}
			go pending.drainBacklog()
			return true
		}
		return pending.abortOverflow(resp)
	}
}

// enqueueBacklog is called with mu held, keeping chunk order across senders.
func (pending *pendingHTTPResponse) enqueueBacklog(ctx context.Context, resp *pb.HTTPResponse) bool {
	size := int64(proto.Size(resp))
	if size > responseBurstBufferBytes-pending.backlogBytes.Load() {
		return pending.abortOverflow(resp)
	}
	pending.backlogBytes.Add(size)
	select {
	case <-pending.done:
		pending.backlogBytes.Add(-size)
		return false
	case <-ctx.Done():
		pending.backlogBytes.Add(-size)
		return false
	case pending.backlog <- resp:
		return true
	default:
		pending.backlogBytes.Add(-size)
		return pending.abortOverflow(resp)
	}
}

func (pending *pendingHTTPResponse) drainBacklog() {
	for {
		select {
		case <-pending.done:
			return
		case <-pending.overflow:
			return
		case resp := <-pending.backlog:
			select {
			case pending.ch <- resp:
				pending.backlogBytes.Add(-int64(proto.Size(resp)))
			case <-pending.done:
				return
			case <-pending.overflow:
				return
			}
		}
	}
}

func (pending *pendingHTTPResponse) abortOverflow(resp *pb.HTTPResponse) bool {
	pending.overflowOnce.Do(func() {
		if pending.overflow != nil {
			close(pending.overflow)
		}
	})
	logWarn("Response buffer full for request %s; aborting response", resp.RequestId)
	if metrics != nil {
		metrics.BackendErrors.Add(1)
	}
	return false
}

func deliverPendingWebSocket(ctx context.Context, data *pb.WebSocketData, tunnel *proxyWebSocketTunnel) bool {
	select {
	case <-tunnel.overflow:
		return false
	default:
	}
	select {
	case tunnel.ch <- data:
		return true
	case <-tunnel.done:
		return false
	case <-ctx.Done():
		return false
	default:
		tunnel.overflowOnce.Do(func() {
			if tunnel.overflow != nil {
				close(tunnel.overflow)
			}
		})
		logWarn("WebSocket buffer full for request %s; closing tunnel", data.RequestId)
		return false
	}
}

func acquireConcurrencySlot(w http.ResponseWriter, semaphore chan struct{}, message string) bool {
	if semaphore == nil {
		return true
	}
	select {
	case semaphore <- struct{}{}:
		return true
	default:
		http.Error(w, message, http.StatusServiceUnavailable)
		return false
	}
}

func markHTTPSpanStatus(span trace.Span, status int) {
	span.SetAttributes(attribute.Int("http.response.status_code", status))
	if status >= 500 {
		span.SetStatus(codes.Error, http.StatusText(status))
	}
}

// --- HTTP Handler for Client Requests ---
func httpHandler(w http.ResponseWriter, r *http.Request) {
	traceCtx := propagation.TraceContext{}.Extract(r.Context(), propagation.HeaderCarrier(r.Header))
	traceCtx, span := otel.Tracer("github.com/SimonWaldherr/HARP/proxy").Start(traceCtx, "HTTP "+r.Method, trace.WithSpanKind(trace.SpanKindServer), trace.WithAttributes(attribute.String("http.request.method", r.Method)))
	defer span.End()
	r = r.WithContext(traceCtx)
	start := time.Now()
	metricShard := uint64(start.UnixNano())
	requestRouteMetrics := metrics.unmatchedRouteMetrics()
	defer func() {
		duration := time.Since(start)
		metrics.RequestsTotal.Add(1)
		requestRouteMetrics.add(metricShard, duration)
	}()

	// CORS handling
	if config.EnableCORS {
		origin := config.CORSAllowedOrigins
		if origin == "" {
			origin = "*"
		}
		w.Header().Set("Access-Control-Allow-Origin", origin)
		w.Header().Set("Access-Control-Allow-Methods", "GET, HEAD, QUERY, POST, PUT, DELETE, OPTIONS, PATCH")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization, X-Request-ID, traceparent, tracestate")
		w.Header().Set("Access-Control-Max-Age", "86400")
		if r.Method == http.MethodOptions {
			markHTTPSpanStatus(span, http.StatusNoContent)
			w.WriteHeader(http.StatusNoContent)
			return
		}
	}

	isWS := isWebSocketUpgrade(r)
	requestSemaphore := requestSem
	busyMessage := "Server busy"
	if isWS {
		requestSemaphore = websocketSem
		busyMessage = "WebSocket capacity exhausted"
	}
	if !acquireConcurrencySlot(w, requestSemaphore, busyMessage) {
		markHTTPSpanStatus(span, http.StatusServiceUnavailable)
		return
	}
	if requestSemaphore != nil {
		defer func() { <-requestSemaphore }()
	}

	// Rate limiting
	clientIP := clientIPFromRemoteAddr(r.RemoteAddr)
	if !rateLimiter.Allow(clientIP) {
		markHTTPSpanStatus(span, http.StatusTooManyRequests)
		metrics.RateLimited.Add(1)
		http.Error(w, "Rate limit exceeded", http.StatusTooManyRequests)
		return
	}

	// Find the best matching backend (longest path wins).
	chosen, matchedRoute, routeAuth := reserveBackend(r.Host, r.URL.Path)

	if matchedRoute != "" {
		requestRouteMetrics = routeAuth.metrics
		if requestRouteMetrics == nil {
			requestRouteMetrics = metrics.routeMetricsFor(matchedRoute)
		}
	}

	if chosen == nil {
		if matchedRoute != "" {
			markHTTPSpanStatus(span, http.StatusServiceUnavailable)
			http.Error(w, "Service temporarily unavailable", http.StatusServiceUnavailable)
			return
		}
		logWarn("No matching route for %s", r.URL.String())
		markHTTPSpanStatus(span, http.StatusNotFound)
		http.NotFound(w, r)
		return
	}
	inflightConn := chosen
	metrics.InflightRequests.Add(1)
	defer func() {
		if inflightConn != nil {
			inflightConn.inflight.Add(-1)
		}
		metrics.InflightRequests.Add(-1)
	}()

	authenticatedRoute := false
	if len(routeAuth.methods) > 0 && !slices.Contains(routeAuth.methods, r.Method) {
		markHTTPSpanStatus(span, http.StatusMethodNotAllowed)
		w.Header().Set("Allow", strings.Join(routeAuth.methods, ", "))
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	if routeAuth.password != "" {
		if !requireBasicAuth(w, r, routeAuth.username, routeAuth.password, "HARP Route") {
			markHTTPSpanStatus(span, http.StatusUnauthorized)
			return
		}
		authenticatedRoute = true
	}

	streamUpload := config.EnableStreamingUploads && chosen.supportsStreamingUploads && !isWS && r.Body != nil && r.Body != http.NoBody && r.ContentLength != 0 && r.Method != http.MethodGet && r.Method != http.MethodHead && r.Method != methodQuery
	var bodyBytes []byte
	var err error
	var interruptUpload func() error
	if streamUpload {
		if config.MaxRequestBodySize > 0 && r.ContentLength > config.MaxRequestBodySize {
			markHTTPSpanStatus(span, http.StatusRequestEntityTooLarge)
			http.Error(w, "Request body too large", http.StatusRequestEntityTooLarge)
			return
		}
		interruptUpload, streamUpload = streamingUploadDeadline(w, configuredRequestTimeout())
	}
	if !streamUpload {
		bodyBytes, err = readRequestBody(r, config.MaxRequestBodySize)
		if err != nil {
			if errors.Is(err, errRequestBodyTooLarge) {
				markHTTPSpanStatus(span, http.StatusRequestEntityTooLarge)
				http.Error(w, "Request body too large", http.StatusRequestEntityTooLarge)
				return
			}
			markHTTPSpanStatus(span, http.StatusBadRequest)
			http.Error(w, "Error reading body", http.StatusBadRequest)
			return
		}
	}
	edgeRequestID := requestIDFromRequest(r)
	w.Header().Set("X-Request-ID", edgeRequestID)
	var forwardHeaders http.Header
	if isWS {
		forwardHeaders = websocketForwardedRequestHeaders(r)
	} else {
		forwardHeaders = forwardedRequestHeaders(r)
	}
	setHTTPHeaderDefault(forwardHeaders, "X-Request-ID", edgeRequestID)
	if authenticatedRoute {
		deleteHTTPHeader(forwardHeaders, "Authorization")
	}

	cacheMethod, cacheLookup := cacheLookupMethod(r.Method)
	onlyIfCached := false
	if cacheLookup {
		requestCacheable, onlyCached := cacheRequestPolicy(r.Header, forwardHeaders)
		onlyIfCached = onlyCached
		cacheLookup = requestCacheable && len(r.Trailer) == 0 && !isWS && config.EnableCache && cacheStore != nil
	}
	cacheStoreResponse := cacheLookup && r.Method != http.MethodHead
	var cacheKey string
	if cacheLookup {
		var cacheBody []byte
		if r.Method != http.MethodHead {
			cacheBody = bodyBytes
		}
		cacheKey = getCacheKey(cacheMethod, r.Host, r.URL.String(), forwardHeaders, cacheBody)
		if resp, ok := cacheStore.Get(cacheKey); ok {
			if resp != nil && resp.Status == http.StatusOK {
				logDebug("Cache hit for %s", r.URL.String())
				metrics.CacheHits.Add(1)
				span.AddEvent("cache.hit")
				markHTTPSpanStatus(span, http.StatusOK)
				writeCachedResponse(w, r.Method, resp)
				return
			}
		}
		metrics.CacheMisses.Add(1)
		span.AddEvent("cache.miss")
	}
	if onlyIfCached {
		markHTTPSpanStatus(span, http.StatusGatewayTimeout)
		http.Error(w, "No cached response available", http.StatusGatewayTimeout)
		return
	}
	if len(r.Trailer) > 0 && !chosen.supportsHTTPTrailers {
		markHTTPSpanStatus(span, http.StatusBadGateway)
		http.Error(w, "Backend does not support request trailers", http.StatusBadGateway)
		return
	}
	if span.SpanContext().IsValid() {
		propagation.TraceContext{}.Inject(traceCtx, propagation.HeaderCarrier(forwardHeaders))
	}

	// Only backend-bound requests need the repeated wire headers and internal ID.
	headers := pb.HeaderMapFromHTTP(forwardHeaders)
	headerValues := pb.HeaderValuesFromHTTP(forwardHeaders)
	if isWS {
		handleWebSocket(w, r, chosen, headers, headerValues)
		return
	}
	reqID := uuid.New().String()

	// Build an HTTPRequest message.
	httpReq := &pb.HTTPRequest{
		Method:        r.Method,
		Url:           r.URL.String(),
		Headers:       headers,
		HeaderValues:  headerValues,
		Body:          pb.BodyStringForLegacy(bodyBytes),
		BodyBytes:     bodyBytes,
		Trailers:      pb.HeaderValuesFromHTTP(r.Trailer),
		StreamingBody: streamUpload,
		ContentLength: r.ContentLength,
		RequestId:     reqID,
		Timestamp:     time.Now().UnixNano(),
	}

	// Prepare channel for response.
	respCh := make(chan *pb.HTTPResponse, responseChannelBufferSize)
	pending := &pendingHTTPResponse{ch: respCh, done: make(chan struct{}), overflow: make(chan struct{})}
	pendingResponses.Set(reqID, pending)
	defer func() {
		pendingResponses.Delete(reqID)
		close(pending.done)
	}()
	var upload *pendingUpload
	var uploadResult <-chan error
	if streamUpload {
		upload = &pendingUpload{credits: make(chan struct{}, 1), done: make(chan struct{}), result: make(chan error, 1), body: r.Body, conn: chosen, interrupt: interruptUpload}
		pendingUploads.Set(reqID, upload)
		defer func() { pendingUploads.Delete(reqID); upload.cancel() }()
	}

	// Send the HTTPRequest to the chosen backend.
	serverMsg := &pb.ServerMessage{Payload: &pb.ServerMessage_HttpRequest{HttpRequest: httpReq}}
	err = sendBackendMessage(chosen, serverMsg)
	if err != nil {
		chosen.failed.Store(true)
		inflightConn.inflight.Add(-1)
		inflightConn = nil
		if !streamUpload && isIdempotentMethod(r.Method) {
			if replacement, _, _ := reserveBackend(r.Host, r.URL.Path); replacement != nil {
				if len(r.Trailer) > 0 && !replacement.supportsHTTPTrailers {
					replacement.inflight.Add(-1)
				} else {
					span.AddEvent("backend.retry")
					logWarn("Backend send failed; retrying %s %s on another pooled connection", r.Method, r.URL.Path)
					chosen = replacement
					inflightConn = replacement
					err = sendBackendMessage(chosen, serverMsg)
					if err != nil {
						chosen.failed.Store(true)
						inflightConn.inflight.Add(-1)
						inflightConn = nil
					}
				}
			}
		}
	}
	if err != nil {
		markHTTPSpanStatus(span, http.StatusBadGateway)
		http.Error(w, "Error forwarding request", http.StatusBadGateway)
		logError("Error sending to backend: %v", err)
		metrics.BackendErrors.Add(1)
		return
	}
	if upload != nil {
		uploadResult = upload.result
		go upload.run(chosen, r, reqID, config.MaxRequestBodySize)
	}

	// Wait for the response while releasing resources promptly when the client
	// disconnects. Reuse one timer across streaming chunks to avoid retaining a
	// new time.After timer for every chunk.
	timeout := configuredRequestTimeout()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	flusher, canFlush := w.(http.Flusher)

waitResponse:
	select {
	case uploadErr := <-uploadResult:
		if uploadErr == nil {
			uploadResult = nil
			goto waitResponse
		}
		if errors.Is(uploadErr, errRequestBodyTooLarge) {
			markHTTPSpanStatus(span, http.StatusRequestEntityTooLarge)
			http.Error(w, "Request body too large", http.StatusRequestEntityTooLarge)
		} else {
			markHTTPSpanStatus(span, http.StatusBadRequest)
			http.Error(w, "Error reading or forwarding body", http.StatusBadRequest)
		}
		return
	case <-pending.overflow:
		markHTTPSpanStatus(span, http.StatusBadGateway)
		metrics.BackendErrors.Add(1)
		http.Error(w, "Backend response buffer full", http.StatusBadGateway)
		return
	case resp := <-respCh:
		if upload != nil {
			upload.cancel()
			if uploadResult != nil {
				select {
				case uploadErr := <-uploadResult:
					if uploadErr != nil {
						if errors.Is(uploadErr, errRequestBodyTooLarge) {
							markHTTPSpanStatus(span, http.StatusRequestEntityTooLarge)
							http.Error(w, "Request body too large", http.StatusRequestEntityTooLarge)
						} else {
							markHTTPSpanStatus(span, http.StatusBadRequest)
							http.Error(w, "Error reading or forwarding body", http.StatusBadRequest)
						}
						return
					}
				case <-timer.C:
					markHTTPSpanStatus(span, http.StatusGatewayTimeout)
					http.Error(w, "Timeout stopping upload", http.StatusGatewayTimeout)
					return
				case <-r.Context().Done():
					return
				}
			}
		}
		isStream := responseHeaderEnabled(resp, pb.StreamHeader)
		firstStatus := int(resp.Status)
		// The gRPC response is final; interim 1xx statuses cannot complete it.
		if firstStatus < 200 || firstStatus > 999 {
			markHTTPSpanStatus(span, http.StatusBadGateway)
			metrics.BackendErrors.Add(1)
			http.Error(w, "Invalid backend response status", http.StatusBadGateway)
			return
		}
		markHTTPSpanStatus(span, firstStatus)
		bodyAllowed := responseBodyAllowed(r.Method, firstStatus)
		if !bodyAllowed {
			isStream = false
		}
		if isStream {
			metrics.ActiveStreams.Add(1)
			defer metrics.ActiveStreams.Add(-1)
		}
		cacheStoreResponse = cacheStoreResponse && !isStream && len(resp.Trailers) == 0 && cacheResponseEligible(resp)
		firstHTTPHeaders := pb.HTTPHeaderFromProto(resp.Headers, resp.HeaderValues)
		declaredTrailers := make(map[string]struct{})
		for _, declaration := range firstHTTPHeaders.Values("Trailer") {
			for _, name := range strings.Split(declaration, ",") {
				name = http.CanonicalHeaderKey(strings.TrimSpace(name))
				if httpguts.ValidHeaderFieldName(name) && httpguts.ValidTrailerHeader(name) && !isHopByHopHeader(name) {
					declaredTrailers[name] = struct{}{}
				}
			}
		}
		for name := range pb.HTTPHeaderFromProto(nil, resp.Trailers) {
			if httpguts.ValidHeaderFieldName(name) && httpguts.ValidTrailerHeader(name) && !isHopByHopHeader(name) {
				declaredTrailers[name] = struct{}{}
			}
		}
		cacheStoreResponse = cacheStoreResponse && len(declaredTrailers) == 0
		firstHTTPHeaders = filterInternalHTTPHeaders(firstHTTPHeaders)
		if isStream || len(resp.Trailers) > 0 {
			deleteHTTPHeader(firstHTTPHeaders, "Content-Length")
		}
		// Request IDs belong to the current edge request, not to a cached response.
		deleteHTTPHeader(firstHTTPHeaders, "X-Request-ID")
		if isStream {
			applyStreamDefaultsHTTP(firstHTTPHeaders, streamTypeFromResponse(resp))
		}
		var bodyBytesBuilder []byte
		wroteHeaders := false
		for {
			select {
			case <-pending.overflow:
				span.SetStatus(codes.Error, "backend response buffer full")
				if wroteHeaders {
					panic(http.ErrAbortHandler)
				}
				http.Error(w, "Backend response buffer full", http.StatusBadGateway)
				return
			default:
			}
			var respBody []byte
			if bodyAllowed {
				respBody = pb.BodyBytesFromProto(resp.Body, resp.BodyBytes)
			}
			if !wroteHeaders {
				if r.Method == http.MethodHead && firstHTTPHeaders.Get("Content-Length") == "" && responseBodyAllowed(http.MethodGet, firstStatus) {
					firstHTTPHeaders.Set("Content-Length", strconv.Itoa(responseBodyLength(resp)))
				}
				copyHTTPHeaders(w.Header(), firstHTTPHeaders)
				for name := range declaredTrailers {
					w.Header().Add("Trailer", name)
				}
				w.Header().Set("X-Request-ID", edgeRequestID)
				appendVia(w.Header())
				w.WriteHeader(firstStatus)
				wroteHeaders = true
			}

			if bodyAllowed && len(respBody) > 0 {
				if _, err := w.Write(respBody); err != nil {
					span.SetStatus(codes.Error, "client write failed")
					return
				}
				if cacheStoreResponse && !isStream {
					bodyBytesBuilder = append(bodyBytesBuilder, respBody...)
				}
				if isStream && canFlush {
					flusher.Flush()
				}
			}

			if !isStream || responseHeaderEnabled(resp, pb.StreamEndHeader) {
				for name, values := range pb.HTTPHeaderFromProto(nil, resp.Trailers) {
					if !httpguts.ValidHeaderFieldName(name) || !httpguts.ValidTrailerHeader(name) || isHopByHopHeader(name) {
						continue
					}
					for _, value := range values {
						if httpguts.ValidHeaderFieldValue(value) {
							w.Header().Add(http.TrailerPrefix+name, value)
						}
					}
				}
				if cacheStoreResponse && !isStream {
					cacheStore.Set(cacheKey, &pb.HTTPResponse{
						Status:       int32(firstStatus),
						Headers:      pb.HeaderMapFromHTTP(firstHTTPHeaders),
						HeaderValues: pb.HeaderValuesFromHTTP(firstHTTPHeaders),
						Body:         cachedLegacyBody(resp, bodyBytesBuilder),
						BodyBytes:    bodyBytesBuilder,
					})
				}
				return
			}

			resetTimer(timer, timeout)
			select {
			case resp = <-respCh:
			case <-pending.overflow:
				span.SetStatus(codes.Error, "backend response buffer full")
				panic(http.ErrAbortHandler)
			case <-timer.C:
				span.SetStatus(codes.Error, "stream timeout")
				metrics.BackendErrors.Add(1)
				logWarn("Stream timeout for request %s", reqID)
				return
			case <-r.Context().Done():
				return
			}
		}
	case <-timer.C:
		markHTTPSpanStatus(span, http.StatusGatewayTimeout)
		http.Error(w, "Timeout waiting for backend", http.StatusGatewayTimeout)
		metrics.BackendErrors.Add(1)
	case <-r.Context().Done():
		return
	}
}

func sendBackendMessage(conn *backendConn, msg *pb.ServerMessage) error {
	conn.mu.Lock()
	err := conn.stream.Send(msg)
	conn.mu.Unlock()
	if err == nil {
		conn.lastActivity.Store(time.Now().UnixNano())
		conn.bytesSent.Add(int64(proto.Size(msg)))
	}
	return err
}

func isIdempotentMethod(method string) bool {
	switch method {
	case http.MethodGet, http.MethodHead, methodQuery, http.MethodPut, http.MethodDelete, http.MethodOptions, http.MethodTrace:
		return true
	default:
		return false
	}
}

func configuredRequestTimeout() time.Duration {
	const defaultTimeout = 30 * time.Second
	if config.RequestTimeout == "" {
		return defaultTimeout
	}
	timeout, err := time.ParseDuration(config.RequestTimeout)
	if err != nil {
		return defaultTimeout
	}
	return timeout
}

func resetTimer(timer *time.Timer, timeout time.Duration) {
	if !timer.Stop() {
		select {
		case <-timer.C:
		default:
		}
	}
	timer.Reset(timeout)
}

type routeAuthConfig struct {
	methods  []string
	username string
	password string
	metrics  *routeMetrics
}

func matchBackend(host, path string) (*backendConn, string, routeAuthConfig) {
	return matchBackendWithReservation(host, path, false)
}

func matchBackendWithReservation(host, path string, reserve bool) (*backendConn, string, routeAuthConfig) {
	requestHost := routeHost(host)

	readMu := &backendsMu.monitoring
	if reserve {
		readMu = backendsMu.readLock()
	} else {
		readMu.RLock()
	}
	defer readMu.RUnlock()
	if backendIndexedPools == len(backends) {
		if conn, route, auth, ok := matchBackendByPathIndex(requestHost, path, reserve); ok {
			return conn, route, auth
		}
		return nil, "", routeAuthConfig{}
	}

	var legacyRequestRoute string
	pools := backendIndex
	// Tests and embedders may replace the legacy map directly. Reconstruct a
	// local ordered view in that exceptional case; production updates maintain
	// backendIndex incrementally during registration and disconnection.
	if len(pools) != len(backends) {
		pools = make([]*backendPool, 0, len(backends))
		for _, pool := range backends {
			pools = append(pools, pool)
		}
		sortBackendIndex(pools)
	}
	for _, pool := range pools {
		route := pool.route
		if (len(pool.conns) == 0 && !pool.managed) || (route.pattern == nil && !matchesRegisteredRoute(path, route.path)) {
			continue
		}
		domainMatches := false
		if route.domainPattern != nil {
			domainMatches = route.domainPattern.MatchString(requestHost)
		} else if route.pattern != nil {
			if legacyRequestRoute == "" {
				legacyRequestRoute = requestHost + path
			}
			domainMatches = route.pattern.MatchString(legacyRequestRoute)
		}
		if !domainMatches {
			continue
		}
		auth := routeAuthConfig{username: route.username, password: route.password, metrics: route.metrics, methods: route.methods}
		if conn := selectBackendForRequest(pool, reserve); conn != nil {
			return conn, route.path, auth
		}
		if pool.managed {
			return nil, route.path, auth
		}
	}
	return nil, "", routeAuthConfig{}
}

func matchBackendByPathIndex(host, path string, reserve bool) (*backendConn, string, routeAuthConfig, bool) {
	if conn, route, auth, ok := matchBackendPools(backendPathIndex[path], host, path, reserve); ok {
		return conn, route, auth, true
	}

	searchEnd := len(path)
	if searchEnd > 1 && path[searchEnd-1] == '/' {
		searchEnd--
		if conn, route, auth, ok := matchBackendPools(backendPathIndex[path[:searchEnd]], host, path, reserve); ok {
			return conn, route, auth, true
		}
	}
	for searchEnd > 0 {
		slash := strings.LastIndexByte(path[:searchEnd], '/')
		if slash < 0 {
			break
		}
		if slash == 0 {
			if conn, route, auth, ok := matchBackendPools(backendPathIndex["/"], host, path, reserve); ok {
				return conn, route, auth, true
			}
			break
		}
		if conn, route, auth, ok := matchBackendPools(backendPathIndex[path[:slash+1]], host, path, reserve); ok {
			return conn, route, auth, true
		}
		if conn, route, auth, ok := matchBackendPools(backendPathIndex[path[:slash]], host, path, reserve); ok {
			return conn, route, auth, true
		}
		searchEnd = slash
	}
	return nil, "", routeAuthConfig{}, false
}

func matchBackendPools(pools []*backendPool, host, path string, reserve bool) (*backendConn, string, routeAuthConfig, bool) {
	for _, pool := range pools {
		route := pool.route
		if (len(pool.conns) == 0 && !pool.managed) || !matchesRegisteredRoute(path, route.path) {
			continue
		}
		domainMatches := route.domainPattern != nil && route.domainPattern.MatchString(host)
		if !domainMatches && route.domainPattern == nil && route.pattern != nil {
			domainMatches = route.pattern.MatchString(host + path)
		}
		if !domainMatches {
			continue
		}
		auth := routeAuthConfig{username: route.username, password: route.password, metrics: route.metrics, methods: route.methods}
		if conn := selectBackendForRequest(pool, reserve); conn != nil {
			return conn, route.path, auth, true
		}
		if pool.managed {
			return nil, route.path, auth, true
		}
	}
	return nil, "", routeAuthConfig{}, false
}

func selectBackendConnection(pool *backendPool) *backendConn {
	now := time.Now()
	count := len(pool.conns)
	if count == 0 {
		return nil
	}
	if config.LoadBalancingStrategy == loadBalancingFirst {
		for _, conn := range pool.conns {
			if conn.selectable(now) {
				return conn
			}
		}
		return nil
	}
	start := atomic.AddUint64(&pool.next, 1) - 1
	if config.LoadBalancingStrategy == loadBalancingWeighted {
		return selectWeightedBackend(pool, now)
	}
	if config.LoadBalancingStrategy == loadBalancingLeast || config.LoadBalancingStrategy == loadBalancingWeightedLeast {
		var selected *backendConn
		var selectedInflight int64
		for offset := 0; offset < count; offset++ {
			conn := pool.conns[int((start+uint64(offset))%uint64(count))]
			if !conn.selectable(now) {
				continue
			}
			inflight := conn.inflight.Load()
			if inflight == 0 {
				return conn
			}
			better := selected == nil
			if selected != nil {
				if config.LoadBalancingStrategy == loadBalancingWeightedLeast {
					better = float64(inflight)/float64(conn.balancingWeight()) < float64(selectedInflight)/float64(selected.balancingWeight())
				} else {
					better = inflight < selectedInflight
				}
			}
			if better {
				selected = conn
				selectedInflight = inflight
			}
		}
		return selected
	}
	for offset := 0; offset < count; offset++ {
		conn := pool.conns[int((start+uint64(offset))%uint64(count))]
		if conn.selectable(now) {
			return conn
		}
	}
	return nil
}

func matchesRegisteredRoute(requestPath, routePath string) bool {
	if routePath == "/" {
		return strings.HasPrefix(requestPath, "/")
	}
	if !strings.HasPrefix(requestPath, routePath) {
		return false
	}
	return strings.HasSuffix(routePath, "/") || len(requestPath) == len(routePath) || requestPath[len(routePath)] == '/'
}

const compatibilityModeV1 = "v1"

func normalizeCompatibilityMode(mode string) string {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "", "current":
		return ""
	case compatibilityModeV1, "legacy":
		return compatibilityModeV1
	default:
		return "invalid"
	}
}

func legacyCompatibilityEnabled() bool {
	return normalizeCompatibilityMode(config.CompatibilityMode) == compatibilityModeV1
}

func backendConnectionPoolLimit() int {
	if legacyCompatibilityEnabled() {
		return 0
	}
	return config.ConnectionPoolSize
}

func routeTarget(host, path string) string {
	return routeHost(host) + path
}

func routeHost(host string) string {
	if host == "" || !strings.Contains(host, ":") {
		return host
	}
	if host[0] == '[' {
		if end := strings.IndexByte(host, ']'); end > 0 {
			return host[1:end]
		}
		return host
	}
	// A non-bracketed host with exactly one colon is a hostname/IPv4 address
	// followed by a port. Multiple colons are an unbracketed IPv6 literal.
	if strings.Count(host, ":") == 1 {
		return host[:strings.LastIndexByte(host, ':')]
	}
	return host
}

func clientIPFromRemoteAddr(remoteAddr string) string {
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		return remoteAddr
	}
	return host
}

func requireBasicAuth(w http.ResponseWriter, r *http.Request, username, password, realm string) bool {
	if password == "" {
		return true
	}
	if username == "" {
		username = "harp"
	}
	gotUser, gotPassword, ok := r.BasicAuth()
	if ok && secureCompare(gotUser, username) && secureCompare(gotPassword, password) {
		return true
	}
	w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Basic realm=%q, charset="UTF-8"`, realm))
	http.Error(w, "Unauthorized", http.StatusUnauthorized)
	return false
}

func requestIDFromRequest(r *http.Request) string {
	for _, value := range r.Header.Values("X-Request-ID") {
		value = strings.TrimSpace(value)
		if value != "" {
			return value
		}
	}
	return uuid.New().String()
}

func secureCompare(got, want string) bool {
	gotHash := sha256.Sum256([]byte(got))
	wantHash := sha256.Sum256([]byte(want))
	return subtle.ConstantTimeCompare(gotHash[:], wantHash[:]) == 1
}

func headerEnabled(headers map[string]string, key string) bool {
	val := strings.TrimSpace(strings.ToLower(headerValue(headers, key)))
	return val == "1" || val == "true" || val == "yes"
}

func headerValue(headers map[string]string, key string) string {
	for k, v := range headers {
		if strings.EqualFold(k, key) {
			return v
		}
	}
	return ""
}

func responseHeaderEnabled(resp *pb.HTTPResponse, key string) bool {
	val := strings.TrimSpace(strings.ToLower(protoHeaderValue(resp.Headers, resp.HeaderValues, key)))
	return val == "1" || val == "true" || val == "yes"
}

func protoHeaderValue(headers map[string]string, values []*pb.HTTPHeader, key string) string {
	for _, header := range values {
		if header != nil && strings.EqualFold(header.Name, key) && len(header.Values) > 0 {
			return header.Values[0]
		}
	}
	return headerValue(headers, key)
}

func streamType(headers map[string]string) string {
	return pb.NormalizeStreamType(headerValue(headers, pb.StreamTypeHeader))
}

func streamTypeFromResponse(resp *pb.HTTPResponse) string {
	return pb.NormalizeStreamType(protoHeaderValue(resp.Headers, resp.HeaderValues, pb.StreamTypeHeader))
}

func applyStreamDefaults(headers map[string]string, typ string) {
	deleteHeader(headers, "Content-Length")
	if contentType := pb.StreamContentType(typ); contentType != "" {
		setHeaderDefault(headers, "Content-Type", contentType)
	}
	if pb.NormalizeStreamType(typ) == pb.StreamTypeSSE {
		setHeaderDefault(headers, "Cache-Control", "no-cache")
		setHeaderDefault(headers, "X-Accel-Buffering", "no")
	}
}

func applyStreamDefaultsHTTP(headers http.Header, typ string) {
	deleteHTTPHeader(headers, "Content-Length")
	if contentType := pb.StreamContentType(typ); contentType != "" {
		setHTTPHeaderDefault(headers, "Content-Type", contentType)
	}
	if pb.NormalizeStreamType(typ) == pb.StreamTypeSSE {
		setHTTPHeaderDefault(headers, "Cache-Control", "no-cache")
		setHTTPHeaderDefault(headers, "X-Accel-Buffering", "no")
	}
}

func setHeaderDefault(headers map[string]string, key, value string) {
	if headerValue(headers, key) == "" {
		headers[key] = value
	}
}

func setHTTPHeaderDefault(headers http.Header, key, value string) {
	if headers.Get(key) == "" {
		headers.Set(key, value)
	}
}

func deleteHeader(headers map[string]string, key string) {
	for k := range headers {
		if strings.EqualFold(k, key) {
			delete(headers, k)
		}
	}
}

func deleteHTTPHeader(headers http.Header, key string) {
	for k := range headers {
		if strings.EqualFold(k, key) {
			// Callers own these slices; clear shared batches before removal.
			clear(headers[k])
			delete(headers, k)
		}
	}
}

func filterInternalHeaders(headers map[string]string) map[string]string {
	out := make(map[string]string, len(headers))
	for k, v := range headers {
		if strings.EqualFold(k, pb.StreamHeader) ||
			strings.EqualFold(k, pb.StreamEndHeader) ||
			strings.EqualFold(k, pb.StreamTypeHeader) {
			continue
		}
		out[k] = v
	}
	return out
}

// filterInternalHTTPHeaders removes transport headers in place. Callers pass
// freshly decoded headers so wire messages and cached responses stay untouched.
func filterInternalHTTPHeaders(headers http.Header) http.Header {
	if headers == nil {
		return make(http.Header)
	}
	connectionTokens := hopByHopConnectionTokens(headers)
	for k := range headers {
		if strings.EqualFold(k, pb.StreamHeader) ||
			strings.EqualFold(k, pb.StreamEndHeader) ||
			strings.EqualFold(k, pb.StreamTypeHeader) ||
			isHopByHopHeader(k) ||
			(len(connectionTokens) > 0 && connectionTokens[strings.ToLower(k)]) {
			// Decoded values share backing storage. Drop removed values so a
			// surviving header cannot retain them for the response lifetime.
			clear(headers[k])
			delete(headers, k)
		}
	}
	return headers
}

func copyHTTPHeaders(dst, src http.Header) {
	valueCount := 0
	for _, values := range src {
		valueCount += len(values)
	}
	storage := make([]string, valueCount)
	for k, values := range src {
		key := http.CanonicalHeaderKey(k)
		if len(values) == 0 {
			delete(dst, key)
			continue
		}
		n := copy(storage, values)
		dst[key] = storage[:n:n]
		storage = storage[n:]
	}
}

func forwardedRequestHeaders(r *http.Request) http.Header {
	headers := removeHopByHopHeaders(r.Header)
	addForwardedHeaders(headers, r)
	return headers
}

func websocketForwardedRequestHeaders(r *http.Request) http.Header {
	headers := removeHopByHopHeaders(r.Header)
	copyHeaderIfPresent(headers, r.Header, "Connection")
	copyHeaderIfPresent(headers, r.Header, "Upgrade")
	addForwardedHeaders(headers, r)
	return headers
}

func addForwardedHeaders(headers http.Header, r *http.Request) {
	if !trustedForwardingPeer(r.RemoteAddr) {
		for name, values := range headers {
			if strings.EqualFold(name, "Forwarded") || strings.EqualFold(name, "X-Real-IP") || (len(name) >= len("X-Forwarded-") && strings.EqualFold(name[:len("X-Forwarded-")], "X-Forwarded-")) {
				clear(values)
				delete(headers, name)
			}
		}
	}
	clientIP := clientIPFromRemoteAddr(r.RemoteAddr)
	if clientIP != "" {
		appendHeaderValue(headers, "X-Forwarded-For", clientIP)
	}
	if r.Host != "" {
		setHTTPHeaderDefault(headers, "X-Forwarded-Host", r.Host)
	}
	proto := "http"
	if r.TLS != nil {
		proto = "https"
	}
	setHTTPHeaderDefault(headers, "X-Forwarded-Proto", proto)
	if port := forwardedPort(r.Host, proto); port != "" {
		setHTTPHeaderDefault(headers, "X-Forwarded-Port", port)
	}
	appendForwardedHeader(headers, clientIP, proto, r.Host)
	appendVia(headers)
}

// Only the immediately connected peer can establish trust in a forwarded chain.
func trustedForwardingPeer(remoteAddr string) bool {
	if len(trustedProxyPrefixes) == 0 {
		return false
	}
	addr, err := netip.ParseAddr(clientIPFromRemoteAddr(remoteAddr))
	if err != nil {
		return false
	}
	addr = addr.Unmap()
	for _, prefix := range trustedProxyPrefixes {
		if prefix.Contains(addr) {
			return true
		}
	}
	return false
}

func copyHeaderIfPresent(dst, src http.Header, key string) {
	values := src.Values(key)
	if len(values) == 0 {
		return
	}
	dst[key] = append([]string(nil), values...)
}

func removeHopByHopHeaders(headers http.Header) http.Header {
	out := make(http.Header, len(headers))
	connectionTokens := hopByHopConnectionTokens(headers)
	for k, values := range headers {
		if isHopByHopHeader(k) || (len(connectionTokens) > 0 && connectionTokens[strings.ToLower(k)]) {
			continue
		}
		out[k] = append([]string(nil), values...)
	}
	return out
}

func hopByHopConnectionTokens(headers http.Header) map[string]bool {
	tokens := make(map[string]bool)
	for _, value := range headers.Values("Connection") {
		for _, token := range strings.Split(value, ",") {
			token = strings.ToLower(strings.TrimSpace(token))
			if token != "" {
				tokens[token] = true
			}
		}
	}
	return tokens
}

func isHopByHopHeader(name string) bool {
	return strings.EqualFold(name, "Connection") ||
		strings.EqualFold(name, "Keep-Alive") ||
		strings.EqualFold(name, "Proxy-Authenticate") ||
		strings.EqualFold(name, "Proxy-Authorization") ||
		strings.EqualFold(name, "TE") ||
		strings.EqualFold(name, "Trailer") ||
		strings.EqualFold(name, "Transfer-Encoding") ||
		strings.EqualFold(name, "Upgrade")
}

func appendHeaderValue(headers http.Header, key, value string) {
	if value == "" {
		return
	}
	headers.Add(key, value)
}

func appendVia(headers http.Header) {
	headers.Add("Via", "1.1 harp")
}

func forwardedPort(host, proto string) string {
	if _, port, err := net.SplitHostPort(host); err == nil {
		return port
	}
	if strings.Contains(host, ":") {
		return ""
	}
	switch proto {
	case "https":
		return "443"
	case "http":
		return "80"
	default:
		return ""
	}
}

func appendForwardedHeader(headers http.Header, clientIP, proto, host string) {
	parts := make([]string, 0, 3)
	if clientIP != "" {
		parts = append(parts, "for="+quoteForwardedValue(clientIP))
	}
	if proto != "" {
		parts = append(parts, "proto="+quoteForwardedValue(proto))
	}
	if host != "" {
		parts = append(parts, "host="+quoteForwardedValue(host))
	}
	if len(parts) > 0 {
		headers.Add("Forwarded", strings.Join(parts, ";"))
	}
}

func quoteForwardedValue(value string) string {
	escaped := strings.ReplaceAll(value, `\`, `\\`)
	escaped = strings.ReplaceAll(escaped, `"`, `\"`)
	return `"` + escaped + `"`
}

// --- Server Starters ---
func startGRPCServer() {
	var opts []grpc.ServerOption
	// Match the SDK's ten-second keepalive, including idle publisher streams.
	opts = append(opts, grpc.KeepaliveEnforcementPolicy(keepalive.EnforcementPolicy{
		MinTime: 10 * time.Second, PermitWithoutStream: true,
	}))

	// Add keepalive parameters with more stable settings
	opts = append(opts, grpc.KeepaliveParams(keepalive.ServerParameters{
		MaxConnectionIdle:     5 * time.Minute,  // Increased from 15s
		MaxConnectionAge:      30 * time.Minute, // Increased from 30s
		MaxConnectionAgeGrace: 30 * time.Second, // Increased from 5s
		Time:                  30 * time.Second, // Increased from 5s
		Timeout:               5 * time.Second,  // Increased from 1s
	}))

	if config.EnableGRPCTLS {
		if config.GRPCTLSCert == "" || config.GRPCTLSKey == "" {
			log.Fatal("grpc-tls enabled but cert or key not provided")
		}
		cert, err := tls.LoadX509KeyPair(config.GRPCTLSCert, config.GRPCTLSKey)
		if err != nil {
			log.Fatalf("Failed to load gRPC TLS credentials: %v", err)
		}
		tlsConfig := &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{cert}}
		if config.GRPCTLSClientCA != "" {
			data, err := os.ReadFile(config.GRPCTLSClientCA)
			if err != nil {
				log.Fatalf("Failed to load client CA: %v", err)
			}
			tlsConfig.ClientCAs = x509.NewCertPool()
			if !tlsConfig.ClientCAs.AppendCertsFromPEM(data) {
				log.Fatal("No certificates in grpcTLSClientCA")
			}
			tlsConfig.ClientAuth = tls.RequireAndVerifyClientCert
		}
		opts = append(opts, grpc.Creds(credentials.NewTLS(tlsConfig)))
	}
	grpcServer := grpc.NewServer(opts...)
	pb.RegisterHarpServiceServer(grpcServer, &harpService{})
	servers.mu.Lock()
	servers.grpc = append(servers.grpc, grpcServer)
	servers.mu.Unlock()
	lis, err := net.Listen("tcp", config.GRPCPort)
	if err != nil {
		log.Fatalf("Failed to listen on %s: %v", config.GRPCPort, err)
	}
	logInfo("gRPC server listening on %s", config.GRPCPort)
	if err := grpcServer.Serve(lis); err != nil && !shuttingDown.Load() {
		log.Fatalf("gRPC server error: %v", err)
	}
}

func startHTTPServer() {
	mux := http.NewServeMux()
	mux.HandleFunc("/", httpHandler)
	registerAdminHandlers(mux)
	registerHealthHandlers(mux)

	server := newConfiguredHTTPServer(config.HTTPPort, mux)
	registerHTTPServer(server)

	logInfo("HTTP server listening on %s", config.HTTPPort)
	if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) && !shuttingDown.Load() {
		log.Fatalf("HTTP server error: %v", err)
	}
}

func startHTTPSServer() {
	if config.HTTPSCert == "" || config.HTTPSKey == "" {
		log.Fatal("https enabled but cert or key not provided")
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/", httpHandler)
	registerAdminHandlers(mux)
	registerHealthHandlers(mux)

	server := newConfiguredHTTPServer(config.HTTPPort, mux)
	server.TLSConfig = &tls.Config{MinVersion: tls.VersionTLS12}
	registerHTTPServer(server)
	logInfo("HTTPS server listening on %s", config.HTTPPort)
	if err := server.ListenAndServeTLS(config.HTTPSCert, config.HTTPSKey); err != nil && !errors.Is(err, http.ErrServerClosed) && !shuttingDown.Load() {
		log.Fatalf("HTTPS server error: %v", err)
	}
}

func newConfiguredHTTPServer(addr string, handler http.Handler) *http.Server {
	server := &http.Server{
		Addr:         addr,
		Handler:      handler,
		ReadTimeout:  configuredDuration(config.ReadTimeout, 30*time.Second),
		WriteTimeout: configuredDuration(config.WriteTimeout, 30*time.Second),
		IdleTimeout:  configuredDuration(config.IdleTimeout, 120*time.Second),
	}
	if config.MaxHeaderSize > 0 {
		server.MaxHeaderBytes = config.MaxHeaderSize
	}
	return server
}

func configuredDuration(value string, fallback time.Duration) time.Duration {
	if value == "" {
		return fallback
	}
	parsed, err := time.ParseDuration(value)
	if err != nil {
		return fallback
	}
	return parsed
}

func startHTTP3Server() {
	if config.HTTPSCert == "" || config.HTTPSKey == "" {
		log.Fatal("http3 enabled but https cert or key not provided")
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/", httpHandler)
	registerAdminHandlers(mux)
	registerHealthHandlers(mux)

	server := &http3.Server{
		Addr:      config.HTTP3Port,
		Handler:   mux,
		TLSConfig: &tls.Config{MinVersion: tls.VersionTLS13},
	}
	servers.mu.Lock()
	servers.http3 = append(servers.http3, server)
	servers.mu.Unlock()
	logInfo("HTTP/3 server listening on %s", config.HTTP3Port)
	if err := server.ListenAndServeTLS(config.HTTPSCert, config.HTTPSKey); err != nil && !shuttingDown.Load() {
		log.Fatalf("HTTP/3 server error: %v", err)
	}
}

func startMetricsServer() {
	if !config.EnableMetrics {
		return
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/metrics", metricsHandler)
	mux.Handle("/debug/pprof/", http.HandlerFunc(pprof.Index))
	mux.Handle("/debug/pprof/cmdline", http.HandlerFunc(pprof.Cmdline))
	mux.Handle("/debug/pprof/profile", http.HandlerFunc(pprof.Profile))
	mux.Handle("/debug/pprof/symbol", http.HandlerFunc(pprof.Symbol))
	mux.Handle("/debug/pprof/trace", http.HandlerFunc(pprof.Trace))
	mux.Handle("/debug/vars", expvar.Handler())

	metricsPort := config.MetricsPort
	if metricsPort == "" {
		metricsPort = ":9090"
	}

	server := &http.Server{
		Addr:    metricsPort,
		Handler: mux,
	}
	registerHTTPServer(server)

	logInfo("Metrics server listening on %s", metricsPort)
	if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) && !shuttingDown.Load() {
		logError("Metrics server error: %v", err)
	}
}

func registerHTTPServer(server *http.Server) {
	servers.mu.Lock()
	servers.http = append(servers.http, server)
	servers.mu.Unlock()
}

func shutdownRunningServers(ctx context.Context) {
	shuttingDown.Store(true)
	servers.mu.Lock()
	httpServers := append([]*http.Server(nil), servers.http...)
	http3Servers := append([]*http3.Server(nil), servers.http3...)
	grpcServers := append([]*grpc.Server(nil), servers.grpc...)
	servers.mu.Unlock()

	var wg sync.WaitGroup
	for _, server := range httpServers {
		wg.Go(func() {
			if err := server.Shutdown(ctx); err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
				logError("HTTP shutdown error: %v", err)
			}
		})
	}
	for _, server := range http3Servers {
		wg.Go(func() {
			if err := server.Shutdown(ctx); err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
				logError("HTTP/3 shutdown error: %v", err)
			}
		})
	}
	for _, server := range grpcServers {
		wg.Go(func() {
			done := make(chan struct{})
			go func() {
				server.GracefulStop()
				close(done)
			}()
			select {
			case <-done:
			case <-ctx.Done():
				server.Stop()
				<-done
			}
		})
	}
	wg.Wait()
}

func loadConfig(path string) {
	file, err := os.Open(path)
	if err != nil {
		log.Fatalf("Unable to open config file: %v", err)
	}
	defer file.Close()
	decoder := json.NewDecoder(file)
	if err := decoder.Decode(&config); err != nil {
		log.Fatalf("Unable to decode config file: %v", err)
	}
	config.CompatibilityMode = normalizeCompatibilityMode(config.CompatibilityMode)

	// Set defaults for new options
	if config.MaxConcurrentRequests == 0 {
		config.MaxConcurrentRequests = 1000
	}
	if config.MaxConcurrentWebSockets == 0 && !legacyCompatibilityEnabled() {
		config.MaxConcurrentWebSockets = 256
	}
	if config.RequestTimeout == "" {
		config.RequestTimeout = "30s"
	}
	if config.ConnectionPoolSize == 0 {
		config.ConnectionPoolSize = 100
	}
	if config.RateLimitPerSecond == 0 {
		config.RateLimitPerSecond = 100
	}
	if config.MaxHeaderSize == 0 {
		config.MaxHeaderSize = 8192
	}
	if config.MaxRequestBodySize == 0 {
		config.MaxRequestBodySize = 10 * 1024 * 1024 // 10MB default
	}
	if config.GracefulShutdownDelay == "" {
		config.GracefulShutdownDelay = "10s"
	}
	if strategy := normalizeLoadBalancingStrategy(config.LoadBalancingStrategy); strategy != "" {
		config.LoadBalancingStrategy = strategy
	}

	if err := validateConfig(config); err != nil {
		log.Fatalf("Config error: %v", err)
	}
	allowedRegistrationRules, err = compileAllowedRegistrationRules(config.AllowedRegistration)
	if err != nil {
		log.Fatalf("Config error: %v", err)
	}
	adminAllowedPrefixes, err = compileAdminAllowedCIDRs(config.AdminAllowedCIDRs)
	if err != nil {
		log.Fatalf("Config error: %v", err)
	}
	trustedProxyPrefixes, err = compileAddressPrefixes("trustedProxyCIDRs", config.TrustedProxyCIDRs)
	if err != nil {
		log.Fatalf("Config error: %v", err)
	}
}

func validateConfig(config Config) error {
	var errs []error
	if err := validatePrivateTunnels(config); err != nil {
		errs = append(errs, err)
	}
	if config.MaxServices < 0 {
		errs = append(errs, errors.New("maxServices must not be negative"))
	}
	if config.GRPCTLSClientCA != "" && !config.EnableGRPCTLS {
		errs = append(errs, errors.New("grpcTLSClientCA requires enableGRPCTLS"))
	}
	if _, err := readIdentityPolicy(config); err != nil {
		errs = append(errs, fmt.Errorf("identity policy: %w", err))
	}

	if config.EnableGRPCTLS && (config.GRPCTLSCert == "" || config.GRPCTLSKey == "") {
		errs = append(errs, errors.New("enableGRPCTLS requires grpcTLSCert and grpcTLSKey"))
	}
	if config.EnableHTTPS && (config.HTTPSCert == "" || config.HTTPSKey == "") {
		errs = append(errs, errors.New("enableHTTPS requires httpsCert and httpsKey"))
	}
	if config.EnableHTTP3 && !config.EnableHTTPS {
		errs = append(errs, errors.New("enableHTTP3 requires enableHTTPS"))
	}
	if normalizeLoadBalancingStrategy(config.LoadBalancingStrategy) == "" {
		errs = append(errs, fmt.Errorf("invalid loadBalancingStrategy %q: use round_robin, first, least_connections, weighted_round_robin or weighted_least_connections", config.LoadBalancingStrategy))
	}
	if normalizeCompatibilityMode(config.CompatibilityMode) == "invalid" {
		errs = append(errs, errors.New("invalid compatibilityMode: use empty/current or v1/legacy"))
	}
	if config.EnableAdminUI && !config.AdminInsecureSkipAuth && config.AdminPassword == "" {
		errs = append(errs, errors.New("enableAdminUI requires adminPassword unless adminInsecureSkipAuth is true"))
	}
	if config.ConnectionPoolSize < 0 {
		errs = append(errs, errors.New("connectionPoolSize must not be negative"))
	}
	if config.MaxConcurrentWebSockets < 0 {
		errs = append(errs, errors.New("maxConcurrentWebSockets must not be negative"))
	}
	if config.CacheMaxItems < 0 {
		errs = append(errs, errors.New("cacheMaxItems must not be negative"))
	}
	for _, field := range []struct {
		name  string
		value string
	}{
		{"cacheTTL", config.CacheTTL},
		{"requestTimeout", config.RequestTimeout},
		{"readTimeout", config.ReadTimeout},
		{"writeTimeout", config.WriteTimeout},
		{"idleTimeout", config.IdleTimeout},
		{"gracefulShutdownDelay", config.GracefulShutdownDelay},
	} {
		if field.value == "" {
			continue
		}
		if _, err := time.ParseDuration(field.value); err != nil {
			errs = append(errs, fmt.Errorf("invalid %s %q: %w", field.name, field.value, err))
		}
	}
	if _, err := compileAllowedRegistrationRules(config.AllowedRegistration); err != nil {
		errs = append(errs, err)
	}
	if _, err := compileAdminAllowedCIDRs(config.AdminAllowedCIDRs); err != nil {
		errs = append(errs, err)
	}
	if _, err := compileAddressPrefixes("trustedProxyCIDRs", config.TrustedProxyCIDRs); err != nil {
		errs = append(errs, err)
	}

	return errors.Join(errs...)
}

func normalizeLoadBalancingStrategy(strategy string) string {
	switch strings.ToLower(strings.TrimSpace(strategy)) {
	case "", loadBalancingRoundRobin, "round-robin", "roundrobin":
		return loadBalancingRoundRobin
	case loadBalancingFirst:
		return loadBalancingFirst
	case loadBalancingLeast, "least-connections", "leastconnections":
		return loadBalancingLeast
	case loadBalancingWeighted, "weighted-round-robin":
		return loadBalancingWeighted
	case loadBalancingWeightedLeast, "weighted-least-connections":
		return loadBalancingWeightedLeast
	default:
		return ""
	}
}

func compileAdminAllowedCIDRs(values []string) ([]netip.Prefix, error) {
	return compileAddressPrefixes("adminAllowedCIDRs", values)
}

func compileAddressPrefixes(field string, values []string) ([]netip.Prefix, error) {
	prefixes := make([]netip.Prefix, 0, len(values))
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value == "" {
			continue
		}
		if strings.Contains(value, "/") {
			prefix, err := netip.ParsePrefix(value)
			if err != nil {
				return nil, fmt.Errorf("invalid %s entry %q: %w", field, value, err)
			}
			prefixes = append(prefixes, prefix.Masked())
			continue
		}
		addr, err := netip.ParseAddr(value)
		if err != nil {
			return nil, fmt.Errorf("invalid %s entry %q: %w", field, value, err)
		}
		prefixes = append(prefixes, netip.PrefixFrom(addr, addr.BitLen()))
	}
	return prefixes, nil
}

func main() {
	configPath := flag.String("config", "config.json", "Path to configuration file")
	flag.Parse()

	startTime = time.Now()
	loadConfig(*configPath)
	shutdownTracing, err := telemetry.Setup(context.Background(), "harp-proxy")
	if err != nil {
		log.Fatalf("Configure tracing: %v", err)
	}
	logInfo("Enhanced HARP proxy starting with configuration: %s", *configPath)
	if config.MaxConcurrentRequests > 0 {
		requestSem = make(chan struct{}, config.MaxConcurrentRequests)
	}
	if config.MaxConcurrentWebSockets > 0 {
		websocketSem = make(chan struct{}, config.MaxConcurrentWebSockets)
	}

	// Always initialize metrics (used in httpHandler unconditionally)
	initMetrics()

	// Initialize rate limiter
	rateLimiter = NewRateLimiter(config.RateLimitPerSecond)

	// Start periodic rate limiter cleanup
	go func() {
		ticker := time.NewTicker(30 * time.Second)
		defer ticker.Stop()
		for range ticker.C {
			rateLimiter.Cleanup()
		}
	}()

	// Initialize cache.
	switch strings.ToLower(config.CacheType) {
	case "memory":
		cacheStore = NewMemoryCache()
	case "disk":
		cacheStore = NewDiskCache(config.DiskCacheDir)
	default:
		cacheStore = nil
		config.EnableCache = false
	}

	// Start metrics server if enabled
	if config.EnableMetrics {
		go startMetricsServer()
	}

	// Start gRPC server.
	go startGRPCServer()

	// Start HTTP/HTTPS/HTTP3 server as configured.
	if config.EnableHTTPS {
		if config.EnableHTTP3 {
			go startHTTP3Server()
		}
		go startHTTPSServer()
	} else {
		go startHTTPServer()
	}

	// Wait for shutdown signal
	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)
	<-quit
	logInfo("Shutdown signal received, draining connections...")

	shutdownDelay := 10 * time.Second
	if d, err := time.ParseDuration(config.GracefulShutdownDelay); err == nil {
		shutdownDelay = d
	}
	ctx, cancel := context.WithTimeout(context.Background(), shutdownDelay)
	defer cancel()

	shutdownRunningServers(ctx)
	if err := shutdownTracing(ctx); err != nil {
		logWarn("Trace shutdown: %v", err)
	}
	logInfo("HARP proxy stopped")
}
