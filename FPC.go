package main

import (
    "bytes"
    "compress/gzip"
    "compress/zlib"
    "crypto/sha1"
    "encoding/json"
    "fmt"
    "io"
    "log"
    "net/http"
    "net/http/pprof"
    "net/url"
    "os"
    "path/filepath"
    "regexp"
    "runtime"
    "runtime/trace"
    "sort"
    "strconv"
    "strings"
    "sync"
    "time"

    "github.com/fatih/color"
    "github.com/go-redis/redis/v8"
    "github.com/joho/godotenv"
    "github.com/patrickmn/go-cache"
    "golang.org/x/net/context"
    "golang.org/x/time/rate"
)

var (
    ctx         = context.Background()  // Context for Redis operations
    rdb         *redis.Client          // Redis client instance for persistent cache
    localCache  *cache.Cache           // In-memory cache for fast access
    corePrefix  = "zc:k:"             // Core prefix for all cache keys
    prefix      string                // Combined prefix (core + config) for cache keys
    debug       bool                  // Debug mode flag for verbose logging
    ignoredURLs = []string{          // URLs that should not be cached
        "/customer",
        "/media",
        "/admin",
        "/checkout",
		"/cf/",
    }
    cachedConfig *CacheConfig         // Cached configuration to avoid repeated env loads
    configOnce   sync.Once           // Ensures single configuration initialization

    // Add colored output formatters
    infoLog  = color.New(color.FgCyan).PrintfFunc()
    warnLog  = color.New(color.FgYellow).PrintfFunc()
    errorLog = color.New(color.FgRed).PrintfFunc()
    debugLog = color.New(color.FgGreen).PrintfFunc()

    requestLimiter = rate.NewLimiter(rate.Limit(250), 500) // 250 requests/second, burst of 500

    memStats = &runtime.MemStats{}  // Add memory stats tracking
)

type CacheConfig struct {
    RedisHost   string
    RedisPort   string
    RedisDB     int
    UseHTTPS    bool
    Host        string
    Prefix      string
    Debug       bool
    CacheTTL    time.Duration
    UseCache    bool
    UseStale    bool
    StaleExpiry time.Duration
    EnableProfile bool
    ProfilePort   string
    SecretKey    string
}

type CacheEntry struct {
    Content  string            `json:"content"`
    Headers  http.Header `json:"headers"`
    Status   int         `json:"status"`
    Expired  bool        `json:"expired"`
}

// init initializes the FPC service with Redis and local cache configuration
func init() {
    if err := godotenv.Load(); err != nil {
        warnLog("Warning: .env file not found\n")
    }

    config := loadConfig()
    prefix = corePrefix + config.Prefix

    // Initialize Redis client
    rdb = redis.NewClient(&redis.Options{
        Addr:     fmt.Sprintf("%s:%s", config.RedisHost, config.RedisPort),
        DB:       config.RedisDB,
        Password: getEnv("REDIS_PASSWORD", ""),
    })

    // Test Redis connection
    _, err := rdb.Ping(ctx).Result()
    if err != nil {
        warnLog("Warning: Redis connection failed: %v. Working in proxy mode with local cache only.\n", err)
        rdb = nil // Set to nil to indicate Redis is unavailable
        config.UseCache = true // Force enable local cache in proxy mode
    }

    // Initialize local cache
    if config.UseCache {
        localCache = cache.New(config.CacheTTL, config.StaleExpiry)
        if config.UseStale {
            localCache.OnEvicted(func(key string, value interface{}) {
                if entry, ok := value.(CacheEntry); ok {
                    entry.Expired = true
                    localCache.Set(key, entry, config.StaleExpiry)
                }
            })
        }
    }
}

// loadConfig loads and caches environment configuration using sync.Once
func loadConfig() *CacheConfig {
    configOnce.Do(func() {
        cachedConfig = &CacheConfig{
            RedisHost:   getEnv("REDIS_HOST", "127.0.0.1"),
            RedisPort:   getEnv("REDIS_PORT", "6379"),
            RedisDB:     getEnvInt("REDIS_DB", 11),
            UseHTTPS:    getEnvBool("HTTPS", true),
            Host:        getEnv("HOST", ""),
            Prefix:      getEnv("PREFIX", "b30_"),
            Debug:       getEnvBool("DEBUG", false),
            CacheTTL:    time.Duration(getEnvInt("CACHE_TTL", 60)) * time.Second,
            UseCache:    getEnvBool("USE_CACHE", false),
            UseStale:    getEnvBool("USE_STALE", true),
            StaleExpiry: time.Duration(getEnvInt("STALE_TTL", 432000)) * time.Second, // 5 days = 432000 seconds
            EnableProfile: getEnvBool("ENABLE_PROFILE", false),
            ProfilePort:  getEnv("PROFILE_PORT", "6060"),
            SecretKey:    getEnv("SECRET_KEY", ""),
        }
    })
    return cachedConfig
}

var httpClient = &http.Client{
    Transport: &http.Transport{
        MaxIdleConns:        100,
        IdleConnTimeout:     90 * time.Second,
        DisableCompression:  false,
        MaxConnsPerHost:     100,
        MaxIdleConnsPerHost: 10,
    },
    Timeout: time.Second * 30,
    // a redirect is for the browser
    CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

func main() {
    port := getEnv("PORT", "8080")
    config := loadConfig()

    // Initialize profiler if enabled
    initProfiler(config)

    // Register HTTP handler
    http.HandleFunc("/", handleRequest)

    // Register cache listing endpoint
    http.HandleFunc("/cache/list", handleSecuredCacheList)

    // Log startup information
    infoLog("FPC Server starting:\n")
    infoLog("- Port: %s\n", port)
    infoLog("- Backend: %s://%s\n", map[bool]string{true: "https", false: "http"}[config.UseHTTPS], config.Host)
    infoLog("- Redis: %s:%s (DB: %d)\n", config.RedisHost, config.RedisPort, config.RedisDB)
    infoLog("- Cache: %v (TTL: %.0fs)\n", config.UseCache, config.CacheTTL.Seconds())
    infoLog("- Cache List URL: http://localhost:%s/cache/list (Secret Key Required)\n", port)
    infoLog("- Cache List JSON: http://localhost:%s/cache/list?format=json\n", port)


	fmt.Println(`
	╔═══════════════════════════════════════════════════════════════════════════════════════╗
	║                                                                                       ║
	║ ███╗   ███╗ █████╗  ██████╗ ███████╗███╗   ██╗████████╗ ██████╗    ██████╗  ██████╗   ║
	║ ████╗ ████║██╔══██╗██╔════╝ ██╔════╝████╗  ██║╚══██╔══╝██╔═══██╗   ██╔════╝ ██╔═══██╗ ║
	║ ██╔████╔██║███████║██║  ███╗█████╗  ██╔██╗ ██║   ██║   ██║   ██║   ██║  ███╗██║   ██║ ║
	║ ██║╚██╔╝██║██╔══██║██║   ██║██╔══╝  ██║╚██╗██║   ██║   ██║   ██║   ██║   ██║██║   ██║ ║
	║ ██║ ╚═╝ ██║██║  ██║╚██████╔╝███████╗██║ ╚████║   ██║   ╚██████╔╝   ╚██████╔╝╚██████╔╝ ║
	║ ╚═╝     ╚═╝╚═╝  ╚═╝ ╚═════╝ ╚══════╝╚═╝  ╚═══╝   ╚═╝    ╚═════╝  ░░ ╚═════╝  ╚═════╝  ║
	║                                                                                       ║
	╚═══════════════════════════════════════════════════════════════════════════════════════╝
	Magento GO(GoGento) Cache Server V1.0.1
	`)
    
    log.Fatal(http.ListenAndServe(":"+port, nil))
}

// initProfiler initializes the pprof profiler if enabled in the configuration
func initProfiler(config *CacheConfig) {
    if !config.EnableProfile {
        return
    }

    // Enable runtime tracing
    tracePath := "trace.out"
    f, err := os.Create(tracePath)
    if err != nil {
        errorLog("Failed to create trace file: %v\n", err)
        return
    }
    if err := trace.Start(f); err != nil {
        errorLog("Failed to start trace: %v\n", err)
        f.Close()
        return
    }

    // Create a new mux for profiling endpoints
    mux := http.NewServeMux()

    // Add runtime stats endpoint
    mux.HandleFunc("/debug/stats", func(w http.ResponseWriter, r *http.Request) {
        runtime.ReadMemStats(memStats)
        fmt.Fprintf(w, "Memory Stats:\n")
        fmt.Fprintf(w, "Alloc = %v MiB\n", memStats.Alloc/1024/1024)
        fmt.Fprintf(w, "TotalAlloc = %v MiB\n", memStats.TotalAlloc/1024/1024)
        fmt.Fprintf(w, "Sys = %v MiB\n", memStats.Sys/1024/1024)
        fmt.Fprintf(w, "NumGC = %v\n", memStats.NumGC)
        fmt.Fprintf(w, "Goroutines = %d\n", runtime.NumGoroutine())
    })

    // Register pprof handlers
    mux.HandleFunc("/debug/pprof/", pprof.Index)
    mux.HandleFunc("/debug/pprof/cmdline", pprof.Cmdline)
    mux.HandleFunc("/debug/pprof/profile", pprof.Profile)
    mux.HandleFunc("/debug/pprof/symbol", pprof.Symbol)
    mux.HandleFunc("/debug/pprof/trace", pprof.Trace)
    mux.Handle("/debug/pprof/heap", pprof.Handler("heap"))
    mux.Handle("/debug/pprof/goroutine", pprof.Handler("goroutine"))
    mux.Handle("/debug/pprof/threadcreate", pprof.Handler("threadcreate"))
    mux.Handle("/debug/pprof/block", pprof.Handler("block"))

    // Start profiler server
    go func() {
        infoLog("Profiler running on port %s\n", config.ProfilePort)
        if err := http.ListenAndServe("127.0.0.1:"+config.ProfilePort, mux); err != nil {
            errorLog("Profiler error: %v\n", err)
        }
    }()
}

// handleRequest processes HTTP requests with multi-level caching strategy
func handleRequest(w http.ResponseWriter, r *http.Request) {
    // Wait for rate limiter
    if err := requestLimiter.Wait(context.Background()); err != nil {
        errorLog("Rate limit exceeded: %v\n", err)
        w.WriteHeader(http.StatusServiceUnavailable)
        return
    }

    startTime := time.Now()
    config := loadConfig()  // Load once at the start

    // This deferred function will run at the end of handleRequest
    defer func() {
        duration := time.Since(startTime)
        w.Header().Set("X-Response-Time", fmt.Sprintf("%.2fms", float64(duration.Microseconds())/1000.0))
        if config.Debug {
            debugLog("Request processed in %.2fms [%s] %s\n", 
                float64(duration.Microseconds())/1000.0,
                r.Method,
                r.URL.Path)
        }
    }()

    // If request is not cacheable (e.g., /media, /admin, non-GET), proxy directly to backend
    if !isCacheable(r) {
        // Track timing for direct proxy requests
        requestStart := time.Now()

        // Add debug headers and logging for non-cacheable URLs
        if config.Debug {
            w.Header().Set("Fast-Cache", "FALSE")
            debugLog("REQUEST URL: %s", r.URL.Path)
        }

        // Forward request to backend server
        entry, err := proxyRequest(r)
        if err != nil {
            errorLog("Proxy error: %v\n", err)
            w.WriteHeader(http.StatusBadGateway)
            return
        }

        // Add proxy timing information to response headers
        w.Header().Set("X-Proxy-Time", fmt.Sprintf("%.2fms", time.Since(requestStart).Seconds()*1000))

        // Serve the proxied content directly without caching
        serveContent(w, *entry, startTime, "FALSE")
        return
    }

    // Pass config to functions that need it
    cacheKeys := getCacheKeys(r, config)
    cacheKey := cacheKeys[0]
    if config.Debug {
        debugLog("\n🔑 Cache Key: %s\n", cacheKey)
        debugLog("📍 URL: %s\n", getUrl(r))
    }

    // Try local cache first
    if config.UseCache {
        cacheStart := time.Now()
        if entry, found := localCache.Get(cacheKey); found {
            cacheEntry := entry.(CacheEntry)
            w.Header().Set("X-Cache-Lookup-Time", fmt.Sprintf("%.2fms", time.Since(cacheStart).Seconds()*1000))
            
            if config.Debug {
                infoLog("✅ Cache HIT (Local) in %.4fms\n", time.Since(cacheStart).Seconds()*1000)
                if cacheEntry.Expired {
                    warnLog("⚠️  Serving stale content (TTL: %.0fs)\n", config.StaleExpiry.Seconds())
                }
            }

            // Async refresh for stale content
            if cacheEntry.Expired {
                refresh := r.Clone(context.Background())
                go func() {
                    if entry, err := proxyRequest(refresh); err == nil && isForEverybody(refresh, entry) {
                        localCache.Set(cacheKey, *entry, config.CacheTTL)
                    }
                }()
            }

            serveContent(w, cacheEntry, startTime, "HIT")
            return
        } else if config.Debug {
            warnLog("❌ Cache MISS (Local)\n")
        }
    }

    // Try Redis if available
    if rdb != nil {
        redisStart := time.Now()
        if entry := getFromRedis(cacheKeys); entry != nil {
            if config.Debug {
                infoLog("✅ Cache HIT (Redis) in %.2fms\n", time.Since(redisStart).Seconds()*1000)
            }
            if config.UseCache {
                localCache.Set(cacheKey, *entry, config.CacheTTL)
            }
            serveContent(w, *entry, startTime, "HIT")
            return
        } else if config.Debug {
            warnLog("❌ Cache MISS (Redis)\n")
        }
    }

    // If we get here, proxy the request
    if config.Debug {
        errorLog("❌ Cache MISS (All) - Proxying to backend\n")
    }
    proxyStart := time.Now()
    entry, err := proxyRequest(r)
    if err != nil {
        errorLog("Proxy error: %v\n", err)
        w.WriteHeader(http.StatusBadGateway)
        return
    }
    w.Header().Set("X-Proxy-Time", fmt.Sprintf("%.2fms", time.Since(proxyStart).Seconds()*1000))

    // Store in local cache
    if config.UseCache && isForEverybody(r, entry) {
        localCache.Set(cacheKey, *entry, config.CacheTTL)
    }

    serveContent(w, *entry, startTime, "MISS")
}

// proxyRequest forwards requests to backend server and handles gzip compression
func proxyRequest(r *http.Request) (*CacheEntry, error) {
    config := loadConfig()
    scheme := "http"
    if config.UseHTTPS {
        scheme = "https"
    }
    backendURL := fmt.Sprintf("%s://%s%s", scheme, config.Host, r.URL.RequestURI())
    
    // Create new request
    proxyReq, err := http.NewRequest(r.Method, backendURL, r.Body)
    if err != nil {
        return nil, err
    }

    // Copy original headers
    proxyReq.Header = r.Header.Clone()
    proxyReq.ContentLength = r.ContentLength
    // Add Accept-Encoding header to handle gzip
    proxyReq.Header.Set("Accept-Encoding", "gzip")

    // Execute request
    resp, err := httpClient.Do(proxyReq)  // Use pooled client
    if err != nil {
        return nil, err
    }
    defer resp.Body.Close()

    var reader io.ReadCloser = resp.Body
    // Check if response is gzipped
    if resp.Header.Get("Content-Encoding") == "gzip" {
        reader, err = gzip.NewReader(resp.Body)
        if err != nil {
            return nil, err
        }
        defer reader.Close()
    }

    // Read body
    body, err := io.ReadAll(reader)
    if err != nil {
        return nil, err
    }

    if config.Debug {
        debugLog("Response size: %d bytes from %s\n", len(body), backendURL)
    }

    // Create cache entry
    entry := &CacheEntry{
        Content: string(body),
        Headers: resp.Header.Clone(),
        Status:  resp.StatusCode,
        Expired: false,
    }
    dropBodyHeaders(entry.Headers)

    return entry, nil
}

// serveContent writes cache entry content to HTTP response with headers
func serveContent(w http.ResponseWriter, entry CacheEntry, startTime time.Time, state string) {
    // Set cached headers
    for key, values := range entry.Headers {
        w.Header()[key] = values
    }

    if w.Header().Get("Content-Type") == "" {
        w.Header().Set("Content-Type", "text/html; charset=UTF-8")
    }
    w.Header().Set("Fast-Cache", state)
    w.Header().Set("Fast-Cache-Time", fmt.Sprintf("%.2fms", time.Since(startTime).Seconds()*1000))
    w.Header().Set("Fast-Cache-Length", fmt.Sprintf("%d", len(entry.Content)))

    // Add debug information at the end of HTML content
    content := entry.Content
    if config := loadConfig(); config.Debug {
        debugInfo := fmt.Sprintf(`
<!-- Fast-Cache Debug Info:
     Time: %.2fms
     Size: %d bytes
     Cache: %s
     Key: %s
     URL: %s
-->`,
            time.Since(startTime).Seconds()*1000,
            len(content),
            w.Header().Get("Fast-Cache"),
            w.Header().Get("Fast-Cache-Key"),
            w.Header().Get("Fast-Cache-URL"))
        
        content = strings.Replace(content, "</body>", debugInfo+"</body>", 1)
    }

    if entry.Status != 0 {
        w.WriteHeader(entry.Status)
    }
    // Write content with debug info
    w.Write([]byte(content))
}

// Parameters of advertisements, the same as in Magento\Framework\App\PageCache\Identifier
var marketing = regexp.MustCompile(`&?(?:_branch_match_id|_bta_[a-z]+|_ga|_gl|_ke|_kx|campid|ceneo_cid|clickId|cof|customid|cx|dclid|dm_i|ef_id|epik|fbclid|gad_source|gbraid|gclid|gclsrc|gdf[a-z]+|hsa_[a-z]+|igshid|mc_[a-z]+|mk[a-z]{3}|msclkid|(?:mtm|matomo)_[a-z]+|pcrid|p(?:iwi)?k_[a-z]+|redirect(?:_log)?_mongo_id|s_kwcid|sb_referer_host|ScCid|siteurl|snrai_[a-z]+|srsltid|tduid|trk_[a-z]+|utm_[a-z]+|wbraid|zanpid)=[^&]+`)

// getCacheKeys makes the keys of the page as Magento makes them, the best one first. New versions (2.4.9) keep the address and the
// sorted parameters apart, older ones the whole address. The parameters of an advertisement change nothing, so the page without
// them is good too.
func getCacheKeys(r *http.Request, config *CacheConfig) []string {
    isHTTPS := r.Header.Get("X-Forwarded-Proto") == "https" || config.UseHTTPS
    var vary interface{}
    if cookie, err := r.Cookie("X-Magento-Vary"); err == nil {
        vary = cookie.Value
        if value, err := url.QueryUnescape(cookie.Value); err == nil {
            vary = value
        }
    }

    whole := getUrl(r)
    clean := marketing.ReplaceAllString(whole, "")
    address, query, _ := strings.Cut(clean, "?")
    _, original, _ := strings.Cut(whole, "?")

    var data [][]interface{}
    for _, one := range []string{original, query} {
        if sorted, ok := sortQuery(one); ok {
            data = append(data, []interface{}{isHTTPS, address, sorted, vary})
        }
    }
    data = append(data, []interface{}{isHTTPS, clean, vary}, []interface{}{isHTTPS, strings.TrimSuffix(clean, "?"), vary})

    var keys []string
    known := map[string]bool{}
    add := func(key string) {
        if !known[key] {
            known[key] = true
            keys = append(keys, key)
        }
    }
    // a program for one store of many: the same values as nginx gives to PHP
    var names, values []string
    store := ""
    for _, name := range []string{"MAGE_RUN_TYPE", "MAGE_RUN_CODE"} {
        if value := getEnv(name, ""); value != "" {
            names, values = append(names, name), append(values, value)
            store += name + "=" + value + "|"
        }
    }
    store = notInID.ReplaceAllString(strings.ReplaceAll(strings.ToUpper(store), ".", "__"), "_")
    for _, one := range data {
        if store != "" {
            // since 2.4.8 the store is also in what is hashed
            add(store + hashStore(one, names, values, config))
        }
        add(store + hashData(one, config))
    }
    return keys
}

var notInID = regexp.MustCompile(`[^A-Z0-9_]`)

// hashStore is sha1(json_encode([...$data, 'MAGE_RUN_TYPE' => 'store'])) of PHP: such a list is an object with numbers
func hashStore(data []interface{}, names []string, values []string, config *CacheConfig) string {
    var parts []string
    for i, one := range data {
        parts = append(parts, fmt.Sprintf("\"%d\":%s", i, toJSON(one)))
    }
    for i, name := range names {
        parts = append(parts, toJSON(name)+":"+toJSON(values[i]))
    }
    return hashText("{"+strings.Join(parts, ",")+"}", config)
}

// toJSON writes as json_encode() of PHP does
func toJSON(data interface{}) string {
    var buffer bytes.Buffer
    encoder := json.NewEncoder(&buffer)
    encoder.SetEscapeHTML(false)
    encoder.Encode(data)
    return strings.ReplaceAll(strings.TrimSpace(buffer.String()), "/", "\\/")
}

// hashData is sha1(json_encode($data)) of PHP
func hashData(data []interface{}, config *CacheConfig) string {
    return hashText(toJSON(data), config)
}

func hashText(jsonStr string, config *CacheConfig) string {
    if config.Debug {
        log.Printf("HASH-DATA: %s", jsonStr)
    }
    return fmt.Sprintf("%X", sha1.Sum([]byte(jsonStr)))
}

var notSimple = regexp.MustCompile(`[\[\]. ]|^\d+$`)

// sortQuery is ksort() and http_build_query() of PHP; false for a list such as a[]=1, that page comes from Magento
func sortQuery(query string) (string, bool) {
    values, err := url.ParseQuery(query)
    if err != nil {
        return "", false
    }
    var names []string
    for name := range values {
        if notSimple.MatchString(name) {
            return "", false
        }
        names = append(names, name)
    }
    sort.Strings(names)
    for i, name := range names {
        all := values[name]
        names[i] = encode(name) + "=" + encode(all[len(all)-1])
    }
    return strings.Join(names, "&"), true
}

// encode is urlencode() of PHP, which also writes "~" as a code
func encode(text string) string {
    return strings.ReplaceAll(url.QueryEscape(text), "~", "%7E")
}

// getFromRedis asks for all keys with one request
func getFromRedis(keys []string) *CacheEntry {
    pipeline := rdb.Pipeline()
    var answers []*redis.StringCmd
    for _, key := range keys {
        // Magento before 2.4.9, and since then
        answers = append(answers, pipeline.HGet(ctx, prefix+key, "d"), pipeline.Get(ctx, loadConfig().Prefix+":"+key))
    }
    pipeline.Exec(ctx)
    for _, answer := range answers {
        if value, err := answer.Bytes(); err == nil {
            if entry := readPage(value); entry != nil {
                return entry
            }
        }
    }
    return nil
}

var serialized = regexp.MustCompile(`^a:\d+:\{s:4:"data";s:(\d+):"`)

// takeData gives the page out of an array of PHP, which Magento 2.4.9 makes with serialize() or igbinary; the page is first in it
func takeData(value []byte) []byte {
    if found := serialized.FindSubmatch(value[:min(len(value), 60)]); found != nil {
        length, _ := strconv.Atoi(string(found[1]))
        if start := len(found[0]); start+length <= len(value) {
            return value[start : start+length]
        }
        return nil
    }
    if len(value) > 17 && bytes.HasPrefix(value, []byte{0, 0, 0, 2}) && string(value[6:12]) == "\x11\x04data" {
        if size := map[byte]int{0x11: 1, 0x12: 2, 0x13: 4}[value[12]]; size > 0 {
            length := 0
            for _, one := range value[13 : 13+size] {
                length = length<<8 + int(one)
            }
            if start := 13 + size; start+length <= len(value) {
                return value[start : start+length]
            }
        }
    }
    return value
}

// readPage reads what Magento has saved: JSON, or "gz:" and two bytes more before what gzcompress() has made
func readPage(value []byte) *CacheEntry {
    value = takeData(value)
    if packed := bytes.TrimPrefix(value, []byte("CACHE_COMPRESSION")); len(packed) < len(value) {
        // as below, with what Magento 2.4.9 writes before it
        value = append([]byte("gz:  "), packed...)
    }
    if len(value) > 5 && (string(value[:2]) == "gz" || string(value[:2]) == "zc") {
        reader, err := zlib.NewReader(bytes.NewReader(value[5:]))
        if err != nil {
            return nil
        }
        defer reader.Close()
        if value, err = io.ReadAll(reader); err != nil {
            return nil
        }
    }
    var page struct {
        Content *string         `json:"content"`
        Status  json.Number     `json:"status_code"`
        Headers json.RawMessage `json:"headers"`
    }
    if json.Unmarshal(value, &page) != nil || page.Content == nil {
        return nil
    }
    entry := &CacheEntry{Content: *page.Content, Headers: http.Header{}, Status: http.StatusOK}
    if status, err := strconv.Atoi(page.Status.String()); err == nil && status > 0 {
        entry.Status = status
    }
    // without headers PHP writes [] and not {}
    var headers map[string]interface{}
    json.Unmarshal(page.Headers, &headers)
    for name, value := range headers {
        if list, ok := value.([]interface{}); ok {
            for _, one := range list {
                entry.Headers.Add(name, fmt.Sprint(one))
            }
        } else {
            entry.Headers.Set(name, fmt.Sprint(value))
        }
    }
    dropBodyHeaders(entry.Headers)
    return entry
}

// dropBodyHeaders takes out what is about the body as it was sent before
func dropBodyHeaders(headers http.Header) {
    for _, name := range []string{"Content-Length", "Content-Encoding", "Transfer-Encoding", "Connection"} {
        headers.Del(name)
    }
}

// isForEverybody tells whether an answer of Magento may be kept in the memory: a page of a visitor with a session has his name,
// his cart or his orders in it
func isForEverybody(r *http.Request, entry *CacheEntry) bool {
    _, err := r.Cookie("PHPSESSID")
    return err != nil && entry.Status == http.StatusOK && len(entry.Headers["Set-Cookie"]) == 0
}

// getUrl constructs full URL with scheme and host
func getUrl(r *http.Request) string {
    config := loadConfig()  // Get config instance

    scheme := "http"
    if r.Header.Get("X-Forwarded-Proto") == "https" || config.UseHTTPS {
        scheme = "https"
    }

    host := r.Host
    if config.Host != "" {
        host = config.Host
    }

    address := fmt.Sprintf("%s://%s%s", scheme, host, r.URL.RequestURI())
    if config.Debug {
        log.Printf("URL: %s", address)
    }
    return address
}

// isCacheable determines if request should be cached based on method and path
func isCacheable(r *http.Request) bool {
    config := loadConfig()

    if config.Debug {
        debugLog("Checking URL: %s\n", r.URL.Path)
    }

    // Check HTTP method first
    if r.Method != http.MethodGet {
        if config.Debug {
            warnLog("Not cacheable - Method %s not allowed\n", r.Method)
        }
        return false
    }

    // Normalize path for consistent checking
    path := strings.TrimRight(r.URL.Path, "/")

    // Check against ignored URLs with early return
    for _, pattern := range ignoredURLs {
        // Remove trailing slash from pattern for comparison
        pattern = strings.TrimRight(pattern, "/")
        if strings.HasPrefix(path, pattern) {
            if config.Debug {
                warnLog("Not cacheable - URL %s matches excluded pattern %s\n", path, pattern)
            }
            return false
        }
    }

    // Special handling for static files
    ext := strings.ToLower(filepath.Ext(r.URL.Path))
    staticExts := map[string]bool{
        ".css":  true,
        ".js":   true,
        ".png":  true,
        ".jpg":  true,
        ".jpeg": true,
        ".gif":  true,
        ".svg":  true,
    }
    
    if staticExts[ext] {
        if config.Debug {
            infoLog("Static file detected: %s\n", r.URL.Path)
        }
        return true
    }

    // If we got here, the URL is cacheable
    if config.Debug {
        infoLog("Cacheable - URL %s passed all checks\n", path)
    }
    return true
}

// getEnv retrieves environment variable with default fallback value
func getEnv(key, defaultValue string) string {
    if value := os.Getenv(key); value != "" {
        return value
    }
    return defaultValue
}

// getEnvBool converts environment variable to boolean with default fallback
func getEnvBool(key string, defaultValue bool) bool {
    if value := os.Getenv(key); value != "" {
        return value == "true" || value == "1"
    }
    return defaultValue
}

// getEnvInt converts environment variable to integer with default fallback
func getEnvInt(key string, defaultValue int) int {
    if value := os.Getenv(key); value != "" {
        if i, err := strconv.Atoi(value); err == nil {
            return i
        }
    }
    return defaultValue
}

// First, define a common struct type to use in both places
type CacheKeyInfo struct {
    Key       string    `json:"key"`
    Size      int       `json:"size"`
    ExpiredAt string    `json:"expired_at,omitempty"`
    IsStale   bool      `json:"is_stale"`
}

// Update the handleSecuredCacheList function
func handleSecuredCacheList(w http.ResponseWriter, r *http.Request) {
    config := loadConfig()
    
    // Check secret key from header or query parameter
    secretKey := r.Header.Get("X-Secret-Key")
    if secretKey == "" {
		// as GET query parameter
        secretKey = r.URL.Query().Get("key")
    }

    // without a key of your own the list is closed
    if config.SecretKey == "" || config.SecretKey == "changeme" || config.SecretKey == "secret" || secretKey != config.SecretKey {
        w.WriteHeader(http.StatusUnauthorized)
        errorLog("Unauthorized cache list access attempt\n")
        return
    }

    format := r.URL.Query().Get("format")
    var cacheKeys []CacheKeyInfo

    // Get items from local cache
    var items map[string]cache.Item
    if localCache != nil {
        items = localCache.Items()
    }
    for k, item := range items {
        if entry, ok := item.Object.(CacheEntry); ok {
            cacheKeys = append(cacheKeys, CacheKeyInfo{
                Key:       k,
                Size:      len(entry.Content),
                ExpiredAt: time.Unix(0, item.Expiration).Format(time.RFC3339),
                IsStale:   entry.Expired,
            })
        }
    }

    switch format {
    case "json":
        w.Header().Set("Content-Type", "application/json")
        json.NewEncoder(w).Encode(cacheKeys)
    default:
        w.Header().Set("Content-Type", "text/html")
        serveHTMLCacheList(w, cacheKeys)
    }
}

func serveHTMLCacheList(w http.ResponseWriter, keys []CacheKeyInfo) {
    tmpl := `<!DOCTYPE html>
    <html>
    <head>
        <title>FPC Cache Keys</title>
        <style>
            body { font-family: Arial, sans-serif; padding: 20px; }
            table { border-collapse: collapse; width: 100%; margin-top: 20px; }
            th, td { border: 1px solid #ddd; padding: 12px; text-align: left; }
            tr:nth-child(even) { background-color: #f9f9f9; }
            th { background-color: #4CAF50; color: white; }
            .stale { color: #ff9800; }
            .active { color: #4CAF50; }
            .count { font-size: 1.2em; margin-bottom: 20px; }
        </style>
    </head>
    <body>
        <h1>FPC Cache Keys</h1>
        <div class="count">Total Keys: %d</div>
        <table>
            <tr>
                <th>Key</th>
                <th>Size</th>
                <th>Expires</th>
                <th>Status</th>
            </tr>
            %s
        </table>
    </body>
    </html>`

    var rows string
    for _, k := range keys {
        status := "active"
        statusClass := "active"
        if k.IsStale {
            status = "stale"
            statusClass = "stale"
        }
        rows += fmt.Sprintf("<tr><td>%s</td><td>%d</td><td>%s</td><td class='%s'>%s</td></tr>",
            k.Key,
            k.Size,
            k.ExpiredAt,
            statusClass,
            status)
    }

    fmt.Fprintf(w, tmpl, len(keys), rows)
}
