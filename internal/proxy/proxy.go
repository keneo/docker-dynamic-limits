package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	model "github.com/keneo/docker-dynamic-limits/internal/model"
)

// SpendingProxy defines the interface for spending tracking operations.
type SpendingProxy interface {
	RegisterContainer(containerID string, budget int64, existingSpending int64) (string, error)
	UpdateBudget(containerID string, budget int64)
	GetSpending(containerID string) int64
	SetSpending(containerID string, cents int64)
	GetProxyAddr(containerID string) string
	AddSpending(containerID string, milliCents int64)
	GetActivity(containerID string) []ProxyActivity
	RecordActivity(containerID string, a ProxyActivity)
	SetScopeSpendingBlocked(scope model.Scope, blocked bool)
}

// OllamaHandler is the interface the proxy uses to dispatch Ollama requests.
type OllamaHandler interface {
	HandleRequest(containerID string, w http.ResponseWriter, r *http.Request)
	OllamaHost() string
}

// InferenceHandler dispatches requests for a local inference server (e.g.
// LM Studio) whose host is matched including the port.
type InferenceHandler interface {
	HandleRequest(containerID string, w http.ResponseWriter, r *http.Request)
	Matches(host string) bool
}

// SpendingTracker tracks API spending per container via an HTTP forward proxy.
type SpendingTracker struct {
	mu       sync.RWMutex
	// containerByAddr maps proxy listener address (ip:port) to container ID
	containerByAddr map[string]string
	// proxyAddrs maps container ID to its proxy listener address
	proxyAddrs map[string]string
	// spending maps container ID to cumulative spending in micro-cents (1 cent = 1_000_000 micro-cents)
	spending map[string]int64
	// budgets maps container ID to budget limit in micro-cents (1 cent = 1_000_000 micro-cents)
	budgets map[string]int64
	// prices maps model name to price-per-token in micro-cents (1/1_000_000 of a cent)
	prices map[string]ModelPricing
	// apiKeys maps hostname (e.g. "api.anthropic.com") to API key
	apiKeys map[string]string
	// onSpendingUpdate is called when spending changes (to persist to store)
	onSpendingUpdate func(containerID string, totalCents int64)
	// transport is the HTTP transport used for outgoing requests (nil = http.DefaultTransport)
	transport http.RoundTripper
	// enabledHosts tracks which provider hosts are enabled for proxying
	enabledHosts map[string]bool
	// ollamaQueue handles Ollama inference requests (nil when Ollama not configured)
	ollamaQueue OllamaHandler
	// lmstudioQueue handles LM Studio inference requests (nil when not configured)
	lmstudioQueue InferenceHandler
	// activity stores recent proxy requests per container
	activity map[string][]ProxyActivity
	// onUpstreamError is called when an upstream API returns an error response
	onUpstreamError func(info UpstreamErrorInfo)
	// errorDedup tracks last webhook fire time per error key to avoid flooding
	errorDedup map[string]time.Time
	// scopeSpendingBlocked tracks which scopes (host, segments) have spending blocked
	scopeSpendingBlocked map[model.Scope]bool
	// containerScopes tracks which scope each container belongs to
	containerScopes map[string]model.Scope
	// resolveByIP resolves a container ID from a source IP address (set by API server)
	resolveByIP func(ip string) string
	// sharedProxyAddr is the address of the shared proxy (set once, returned by RegisterContainer)
	sharedProxyAddr string
}

// UpstreamErrorInfo describes an error returned by an upstream API provider.
type UpstreamErrorInfo struct {
	ContainerID  string `json:"container_id"`
	Host         string `json:"host"`
	StatusCode   int    `json:"status_code"`
	ErrorType    string `json:"error_type,omitempty"`
	ErrorMessage string `json:"error_message,omitempty"`
	RequestID    string `json:"request_id,omitempty"`
}

// ModelPricing holds per-token costs in micro-cents.
type ModelPricing struct {
	InputPerToken  int64 `json:"input_per_token"`
	OutputPerToken int64 `json:"output_per_token"`
}

// ProxyActivity records a single proxied request.
type ProxyActivity struct {
	Timestamp    time.Time `json:"timestamp"`
	Host         string    `json:"host"`
	Path         string    `json:"path"`
	Method       string    `json:"method"`
	RequestBody  string    `json:"request_body"`
	StatusCode   int       `json:"status_code"`
	ResponseBody string    `json:"response_body"`
	Model        string    `json:"model"`
	InputTokens  int64     `json:"input_tokens"`
	OutputTokens int64     `json:"output_tokens"`
	CostMicro    int64     `json:"cost_micro"`
	DurationMs   int64     `json:"duration_ms"`
	Error        string    `json:"error,omitempty"`
}

const (
	maxActivityPerContainer = 20
	maxBodySize             = 4096
)

// NewSpendingTracker creates a new spending tracker.
func NewSpendingTracker(onUpdate func(containerID string, totalCents int64)) *SpendingTracker {
	return &SpendingTracker{
		containerByAddr:      make(map[string]string),
		proxyAddrs:           make(map[string]string),
		spending:             make(map[string]int64),
		budgets:              make(map[string]int64),
		prices:               defaultPrices(),
		apiKeys:              make(map[string]string),
		onSpendingUpdate:     onUpdate,
		enabledHosts:         make(map[string]bool),
		activity:             make(map[string][]ProxyActivity),
		errorDedup:           make(map[string]time.Time),
		scopeSpendingBlocked: make(map[model.Scope]bool),
		containerScopes:      make(map[string]model.Scope),
	}
}

func defaultPrices() map[string]ModelPricing {
	// Prices in micro-cents per token (1 cent = 1_000_000 micro-cents)
	// These are approximate — users can override via config
	return map[string]ModelPricing{
		// OpenAI
		"gpt-4":         {InputPerToken: 3000, OutputPerToken: 6000},   // $0.03/$0.06 per 1K
		"gpt-4-turbo":   {InputPerToken: 1000, OutputPerToken: 3000},   // $0.01/$0.03 per 1K
		"gpt-4o":        {InputPerToken: 250, OutputPerToken: 1000},    // $0.0025/$0.01 per 1K
		"gpt-4o-mini":   {InputPerToken: 15, OutputPerToken: 60},       // $0.00015/$0.0006 per 1K
		"gpt-3.5-turbo": {InputPerToken: 50, OutputPerToken: 150},      // $0.0005/$0.0015 per 1K
		// Anthropic
		"claude-3-opus":   {InputPerToken: 1500, OutputPerToken: 7500},  // $0.015/$0.075 per 1K
		"claude-3-sonnet": {InputPerToken: 300, OutputPerToken: 1500},   // $0.003/$0.015 per 1K
		"claude-3-haiku":  {InputPerToken: 25, OutputPerToken: 125},     // $0.00025/$0.00125 per 1K
		"claude-haiku-4-5": {InputPerToken: 80, OutputPerToken: 400},   // $0.0008/$0.004 per 1K
	}
}

// SeedSpending pre-loads spending totals (in milli-cents) so that
// incremental updates don't start from zero after a daemon restart.
func (st *SpendingTracker) SeedSpending(totals map[string]int64) {
	st.mu.Lock()
	defer st.mu.Unlock()
	for id, milliCents := range totals {
		st.spending[id] = milliCents * 1_000 // milli-cents → micro-cents
	}
}

// RegisterContainer sets up proxy tracking for a container.
// Returns the proxy address to use as HTTP_PROXY.
// If a shared proxy address is configured, returns that instead of creating a per-container listener.
func (st *SpendingTracker) RegisterContainer(containerID string, budget int64, existingSpending int64) (string, error) {
	st.mu.Lock()
	shared := st.sharedProxyAddr
	st.spending[containerID] = existingSpending * 1_000 // milli-cents → micro-cents
	st.budgets[containerID] = budget * 1_000            // milli-cents → micro-cents
	st.mu.Unlock()

	// Use shared proxy if configured (containers identified by source IP)
	if shared != "" {
		st.mu.Lock()
		st.proxyAddrs[containerID] = shared
		st.mu.Unlock()
		log.Printf("[proxy] registered container %s on shared proxy %s (budget: %d milli-cents)", containerID, shared, budget)
		return shared, nil
	}

	// Fallback: per-container proxy listener (legacy)
	listener, err := net.Listen("tcp", "0.0.0.0:0")
	if err != nil {
		return "", fmt.Errorf("listen: %w", err)
	}
	addr := listener.Addr().String()

	st.mu.Lock()
	st.containerByAddr[addr] = containerID
	st.proxyAddrs[containerID] = addr
	st.mu.Unlock()

	proxy := &http.Server{
		Handler: st.proxyHandler(containerID),
	}
	go proxy.Serve(listener)

	log.Printf("[proxy] started per-container proxy for %s on %s (budget: %d milli-cents)", containerID, addr, budget)
	return addr, nil
}

// SetIPResolver sets the callback for resolving container ID from source IP.
// This is used by the shared proxy to identify containers without per-container ports.
func (st *SpendingTracker) SetIPResolver(fn func(ip string) string) {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.resolveByIP = fn
}

// SetSharedProxyAddr sets the address of the shared proxy.
// When set, RegisterContainer returns this address instead of creating per-container listeners.
func (st *SpendingTracker) SetSharedProxyAddr(addr string) {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.sharedProxyAddr = addr
}

// SharedProxyHandler returns an HTTP handler for the shared proxy endpoint.
// Containers are identified by source IP instead of per-container listener ports.
// Returns 407 Proxy Authentication Required if the container can't be identified.
func (st *SpendingTracker) SharedProxyHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// CONNECT is handled separately
		if r.Method == http.MethodConnect {
			st.sharedHandleConnect(w, r)
			return
		}

		// Resolve container from source IP
		host, _, _ := net.SplitHostPort(r.RemoteAddr)
		if host == "" {
			host = r.RemoteAddr
		}

		st.mu.RLock()
		resolver := st.resolveByIP
		st.mu.RUnlock()

		containerID := ""
		if resolver != nil {
			containerID = resolver(host)
		}
		if containerID == "" {
			http.Error(w, `{"error":"unknown container — set HTTP_PROXY to your per-container proxy or ensure container is registered"}`, http.StatusProxyAuthRequired)
			return
		}

		// Delegate to the per-container handler
		st.proxyHandler(containerID).ServeHTTP(w, r)
	})
}

func (st *SpendingTracker) sharedHandleConnect(w http.ResponseWriter, r *http.Request) {
	// Resolve container from source IP
	host, _, _ := net.SplitHostPort(r.RemoteAddr)
	if host == "" {
		host = r.RemoteAddr
	}

	st.mu.RLock()
	resolver := st.resolveByIP
	st.mu.RUnlock()

	containerID := ""
	if resolver != nil {
		containerID = resolver(host)
	}
	if containerID == "" {
		http.Error(w, "unknown container", http.StatusProxyAuthRequired)
		return
	}

	// Delegate to the existing CONNECT handler
	st.handleConnect(containerID, w, r)
}

// UpdateBudget changes the spending budget for a container (budget in milli-cents).
func (st *SpendingTracker) UpdateBudget(containerID string, budget int64) {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.budgets[containerID] = budget * 1_000 // milli-cents → micro-cents
}

// GetSpending returns current spending in milli-cents for a container.
func (st *SpendingTracker) GetSpending(containerID string) int64 {
	st.mu.RLock()
	defer st.mu.RUnlock()
	return st.spending[containerID] / 1_000 // micro-cents → milli-cents
}

// SetSpending sets the current spending for a container (milli-cents, e.g., after loading from store).
func (st *SpendingTracker) SetSpending(containerID string, milliCents int64) {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.spending[containerID] = milliCents * 1_000 // milli-cents → micro-cents
}

// GetProxyAddr returns the proxy listener address for a container.
func (st *SpendingTracker) GetProxyAddr(containerID string) string {
	st.mu.RLock()
	defer st.mu.RUnlock()
	return st.proxyAddrs[containerID]
}

// SetAPIKeys configures API keys for tracked hosts.
// Keys map hostname (e.g. "api.anthropic.com") to the API key string.
func (st *SpendingTracker) SetAPIKeys(keys map[string]string) {
	st.mu.Lock()
	defer st.mu.Unlock()
	for k, v := range keys {
		st.apiKeys[k] = v
	}
}

// SetAPIKey sets or updates a single API key for a host.
func (st *SpendingTracker) SetAPIKey(host string, key string) {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.apiKeys[host] = key
}

// HasAPIKey returns true if an API key is configured for the given host.
func (st *SpendingTracker) HasAPIKey(host string) bool {
	st.mu.RLock()
	defer st.mu.RUnlock()
	return st.apiKeys[host] != ""
}

// AddSpending adds milliCents to the spending for a container.
func (st *SpendingTracker) AddSpending(containerID string, milliCents int64) {
	st.mu.Lock()
	st.spending[containerID] += milliCents * 1_000 // milli-cents → micro-cents
	newTotal := st.spending[containerID]
	st.mu.Unlock()
	if st.onSpendingUpdate != nil {
		st.onSpendingUpdate(containerID, newTotal/1_000)
	}
}

// SetOllamaHandler sets the handler for Ollama inference requests.
func (st *SpendingTracker) SetOllamaHandler(h OllamaHandler) {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.ollamaQueue = h
}

// SetErrorCallback sets the callback invoked when an upstream API returns an error.
func (st *SpendingTracker) SetErrorCallback(fn func(info UpstreamErrorInfo)) {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.onUpstreamError = fn
}

// SetEnabledHosts sets which provider hosts are enabled.
func (st *SpendingTracker) SetEnabledHosts(hosts map[string]bool) {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.enabledHosts = make(map[string]bool)
	for k, v := range hosts {
		st.enabledHosts[k] = v
	}
}

// EnableHost enables or disables a provider host at runtime.
func (st *SpendingTracker) EnableHost(host string, enabled bool) {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.enabledHosts[host] = enabled
}

// GetEnabledHosts returns a copy of the enabled hosts map.
func (st *SpendingTracker) GetEnabledHosts() map[string]bool {
	st.mu.RLock()
	defer st.mu.RUnlock()
	result := make(map[string]bool)
	for k, v := range st.enabledHosts {
		result[k] = v
	}
	return result
}

// SetScopeSpendingBlocked sets the spending blocked flag for a given scope.
// When true, tracked API calls for containers in that scope are rejected with 429.
func (st *SpendingTracker) SetScopeSpendingBlocked(scope model.Scope, blocked bool) {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.scopeSpendingBlocked[scope] = blocked
}

// isScopeSpendingBlocked returns true if spending is blocked for the container's scope(s).
// Checks both host scope and the container's segment scope (if any).
func (st *SpendingTracker) isScopeSpendingBlocked(containerID string) bool {
	st.mu.RLock()
	defer st.mu.RUnlock()
	if st.scopeSpendingBlocked[model.ScopeHost] {
		return true
	}
	if scope, ok := st.containerScopes[containerID]; ok && scope != model.ScopeHost {
		if st.scopeSpendingBlocked[scope] {
			return true
		}
	}
	return false
}

// SetContainerScope records which scope a container belongs to.
func (st *SpendingTracker) SetContainerScope(containerID string, scope model.Scope) {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.containerScopes[containerID] = scope
}

// RecordActivity appends a proxy activity entry for a container.
func (st *SpendingTracker) RecordActivity(containerID string, a ProxyActivity) {
	st.mu.Lock()
	defer st.mu.Unlock()
	entries := st.activity[containerID]
	entries = append(entries, a)
	if len(entries) > maxActivityPerContainer {
		entries = entries[len(entries)-maxActivityPerContainer:]
	}
	st.activity[containerID] = entries
}

// GetActivity returns recent proxy activity for a container (most recent last).
func (st *SpendingTracker) GetActivity(containerID string) []ProxyActivity {
	st.mu.RLock()
	defer st.mu.RUnlock()
	entries := st.activity[containerID]
	result := make([]ProxyActivity, len(entries))
	copy(result, entries)
	return result
}

// truncateBody truncates a byte slice to maxBodySize and returns it as a string.
func truncateBody(b []byte) string {
	if len(b) <= maxBodySize {
		return string(b)
	}
	return string(b[:maxBodySize]) + "..."
}

func (st *SpendingTracker) isOllamaHost(host string) bool {
	name, h := st.inferenceFor(host)
	if h == nil || name != "ollama" {
		return false
	}
	st.mu.RLock()
	defer st.mu.RUnlock()
	return st.enabledHosts["ollama"]
}

// SetLMStudioHandler sets the handler for LM Studio inference requests.
func (st *SpendingTracker) SetLMStudioHandler(h InferenceHandler) {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.lmstudioQueue = h
}

// inferenceFor returns the local inference provider ("lmstudio", "ollama")
// whose server a request host targets, regardless of whether it is enabled.
// LM Studio is checked first: it matches host and port, while Ollama matches
// by hostname, so both may run on one host on different ports.
func (st *SpendingTracker) inferenceFor(host string) (string, func(string, http.ResponseWriter, *http.Request)) {
	st.mu.RLock()
	lq, oq := st.lmstudioQueue, st.ollamaQueue
	st.mu.RUnlock()
	if lq != nil && lq.Matches(host) {
		return "lmstudio", lq.HandleRequest
	}
	if oq != nil {
		if m, ok := oq.(interface{ Matches(string) bool }); ok {
			if m.Matches(host) {
				return "ollama", oq.HandleRequest
			}
		} else if stripPort(host) == oq.OllamaHost() {
			return "ollama", oq.HandleRequest
		}
	}
	return "", nil
}

// isDisabledProvider returns true if the host is a known provider that is explicitly disabled.
func (st *SpendingTracker) isDisabledProvider(host string) bool {
	// Check local inference hosts (LM Studio, Ollama) first: they may share
	// a hostname with nothing else, but must be judged by their own flag.
	if name, handler := st.inferenceFor(host); handler != nil {
		st.mu.RLock()
		defer st.mu.RUnlock()
		return !st.enabledHosts[name]
	}
	h := stripPort(host)
	st.mu.RLock()
	defer st.mu.RUnlock()
	// Check cloud API hosts
	if IsTrackedAPIHost(h) {
		if len(st.enabledHosts) > 0 && !st.enabledHosts[h] {
			return true
		}
	}
	return false
}

func (st *SpendingTracker) proxyHandler(containerID string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Block requests to disabled providers
		if st.isDisabledProvider(r.Host) {
			st.RecordActivity(containerID, ProxyActivity{
				Timestamp:  time.Now(),
				Host:       stripPort(r.Host),
				Path:       r.URL.Path,
				Method:     r.Method,
				StatusCode: http.StatusForbidden,
				Error:      "provider disabled in ddl proxy",
			})
			http.Error(w, `{"error":"provider disabled in ddl proxy"}`, http.StatusForbidden)
			return
		}

		// Dispatch local inference requests (LM Studio, Ollama) to their bid queue
		if _, handle := st.inferenceFor(r.Host); handle != nil {
			handle(containerID, w, r)
			return
		}

		// Check if budget is exceeded before proxying
		st.mu.RLock()
		budget := st.budgets[containerID]
		spent := st.spending[containerID]
		st.mu.RUnlock()

		isAPICall := st.isTrackedAPI(r.Host)

		if isAPICall && budget > 0 && spent >= budget {
			st.RecordActivity(containerID, ProxyActivity{
				Timestamp:  time.Now(),
				Host:       stripPort(r.Host),
				Path:       r.URL.Path,
				Method:     r.Method,
				StatusCode: http.StatusTooManyRequests,
				Error:      "spending budget exceeded",
			})
			http.Error(w, `{"error":"spending budget exceeded"}`, http.StatusTooManyRequests)
			return
		}

		if isAPICall && st.isScopeSpendingBlocked(containerID) {
			st.RecordActivity(containerID, ProxyActivity{
				Timestamp:  time.Now(),
				Host:       stripPort(r.Host),
				Path:       r.URL.Path,
				Method:     r.Method,
				StatusCode: http.StatusTooManyRequests,
				Error:      "spending limit exceeded",
			})
			http.Error(w, `{"error":"spending limit exceeded"}`, http.StatusTooManyRequests)
			return
		}

		// Buffer request body for tracked API calls (needed for activity recording)
		var reqBody []byte
		if isAPICall && r.Body != nil {
			reqBody, _ = io.ReadAll(r.Body)
			r.Body = io.NopCloser(bytes.NewReader(reqBody))
		}

		// Forward the request
		// For tracked API hosts with configured keys, upgrade to HTTPS and inject auth
		st.mu.RLock()
		apiKey := ""
		if isAPICall {
			host := stripPort(r.Host)
			apiKey = st.apiKeys[host]
		}
		st.mu.RUnlock()

		var targetURL string
		if isAPICall && apiKey != "" {
			// Build HTTPS URL explicitly — relay HTTP→HTTPS
			host := stripPort(r.Host)
			targetURL = "https://" + host + r.URL.Path
			if r.URL.RawQuery != "" {
				targetURL += "?" + r.URL.RawQuery
			}
		} else {
			targetURL = r.URL.String()
		}

		outReq, err := http.NewRequestWithContext(r.Context(), r.Method, targetURL, r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		outReq.Header = r.Header.Clone()
		outReq.ContentLength = r.ContentLength
		if isAPICall {
			// Usage is read from the response body, so it must not come back
			// compressed: without a client-set Accept-Encoding the transport
			// negotiates gzip itself and decompresses transparently.
			outReq.Header.Del("Accept-Encoding")
		}

		// When relaying with API keys, strip container-provided auth and inject ours
		if isAPICall && apiKey != "" {
			outReq.Header.Del("Authorization")
			outReq.Header.Del("x-api-key")
			host := stripPort(r.Host)
			switch host {
			case "api.anthropic.com":
				outReq.Header.Set("x-api-key", apiKey)
				if outReq.Header.Get("anthropic-version") == "" {
					outReq.Header.Set("anthropic-version", "2023-06-01")
				}
			case "api.openai.com", OpenRouterHost:
				outReq.Header.Set("Authorization", "Bearer "+apiKey)
			}
		}

		transport := st.transport
		if transport == nil {
			transport = http.DefaultTransport
		}
		start := time.Now()
		resp, err := transport.RoundTrip(outReq)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		durationMs := time.Since(start).Milliseconds()

		// Streamed responses (server-sent events) of tracked APIs are passed
		// through as they arrive and billed from the usage in the stream once
		// it ends.
		if isAPICall && resp.StatusCode < 400 && isEventStream(resp.Header.Get("Content-Type")) {
			for k, vv := range resp.Header {
				for _, v := range vv {
					w.Header().Add(k, v)
				}
			}
			w.Header().Del("Content-Length")
			w.WriteHeader(resp.StatusCode)
			body := copyStream(w, resp.Body)
			durationMs := time.Since(start).Milliseconds()
			act := st.trackSpendingWithActivity(containerID, r.Host, r.URL.Path, r.Method, reqBody, body, resp.Header.Get("Content-Type"), resp.StatusCode, durationMs)
			st.RecordActivity(containerID, act)
			return
		}

		// If it's a tracked API, read the body to extract usage
		var body []byte
		if isAPICall {
			body, err = io.ReadAll(resp.Body)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadGateway)
				return
			}
			act := st.trackSpendingWithActivity(containerID, r.Host, r.URL.Path, r.Method, reqBody, body, resp.Header.Get("Content-Type"), resp.StatusCode, durationMs)
			st.RecordActivity(containerID, act)

			// Detect upstream errors and fire callback (deduplicated)
			if resp.StatusCode >= 400 {
				st.handleUpstreamError(containerID, r.Host, resp.StatusCode, body)
			}
		}

		// Copy response headers
		for k, vv := range resp.Header {
			for _, v := range vv {
				w.Header().Add(k, v)
			}
		}
		w.WriteHeader(resp.StatusCode)

		if isAPICall {
			w.Write(body)
		} else {
			io.Copy(w, resp.Body)
		}
	})
}

func isEventStream(contentType string) bool {
	return strings.HasPrefix(strings.ToLower(contentType), "text/event-stream")
}

// maxStreamCapture bounds how much of a streamed response is kept for usage
// parsing; the rest is still forwarded to the client.
const maxStreamCapture = 16 << 20

// copyStream forwards a streamed response to the client, flushing after each
// read, and returns what was forwarded (up to maxStreamCapture). It stops
// when the upstream ends or the client goes away.
func copyStream(w http.ResponseWriter, src io.Reader) []byte {
	flusher, _ := w.(http.Flusher)
	var captured bytes.Buffer
	buf := make([]byte, 32*1024)
	for {
		n, err := src.Read(buf)
		if n > 0 {
			if captured.Len()+n <= maxStreamCapture {
				captured.Write(buf[:n])
			}
			if _, werr := w.Write(buf[:n]); werr != nil {
				return captured.Bytes()
			}
			if flusher != nil {
				flusher.Flush()
			}
		}
		if err != nil {
			return captured.Bytes()
		}
	}
}

// IsTrackedAPIHost returns true if the host is a tracked API endpoint.
func IsTrackedAPIHost(host string) bool {
	tracked := []string{
		"api.openai.com",
		"api.anthropic.com",
		OpenRouterHost,
	}
	for _, h := range tracked {
		if strings.Contains(host, h) {
			return true
		}
	}
	return false
}

func (st *SpendingTracker) isTrackedAPI(host string) bool {
	if !IsTrackedAPIHost(host) {
		return false
	}
	st.mu.RLock()
	defer st.mu.RUnlock()
	// If enabledHosts is empty (no explicit config), fall back to checking IsTrackedAPIHost only
	if len(st.enabledHosts) == 0 {
		return true
	}
	h := stripPort(host)
	return st.enabledHosts[h]
}

// trackSpending is a convenience wrapper for tests that don't need activity data.
func (st *SpendingTracker) trackSpending(containerID string, host string, respBody []byte) {
	st.trackSpendingWithActivity(containerID, host, "", "", nil, respBody, "application/json", 0, 0)
}

// trackSpendingWithActivity charges a tracked API response to the container
// and returns its activity record. Anthropic and OpenAI are priced from the
// model price table and token counts; OpenRouter from the cost it reports
// (usage.cost in USD), or a conservative token estimate when that is missing.
func (st *SpendingTracker) trackSpendingWithActivity(containerID string, host string, path string, method string, reqBody []byte, respBody []byte, contentType string, statusCode int, durationMs int64) ProxyActivity {
	act := ProxyActivity{
		Timestamp:    time.Now(),
		Host:         stripPort(host),
		Path:         path,
		Method:       method,
		RequestBody:  truncateBody(reqBody),
		StatusCode:   statusCode,
		ResponseBody: truncateBody(respBody),
		DurationMs:   durationMs,
	}

	u, ok := parseUsage(respBody, contentType)
	if !ok {
		return act
	}
	act.Model = u.Model
	act.InputTokens = u.InputTokens
	act.OutputTokens = u.OutputTokens

	var costMicroCents int64
	how := ""
	if stripPort(host) == OpenRouterHost {
		switch {
		case u.CostUSD != nil:
			costMicroCents = usdToMicroCents(*u.CostUSD)
			how = fmt.Sprintf("reported cost $%.6f", *u.CostUSD)
		case u.InputTokens > 0 || u.OutputTokens > 0:
			costMicroCents = CalculateSpendingMicroCents(u.InputTokens, u.OutputTokens, openRouterFallbackPricing)
			how = "no cost reported, conservative estimate"
		}
	} else {
		if u.InputTokens == 0 && u.OutputTokens == 0 {
			return act
		}
		// Find pricing for this model
		modelName := normalizeModelName(u.Model)
		st.mu.RLock()
		pricing, found := st.prices[modelName]
		st.mu.RUnlock()
		if !found {
			pricing = ModelPricing{InputPerToken: 1000, OutputPerToken: 3000}
		}
		costMicroCents = CalculateSpendingMicroCents(u.InputTokens, u.OutputTokens, pricing)
		how = "price table"
	}
	if costMicroCents == 0 {
		return act
	}
	act.CostMicro = costMicroCents

	st.mu.Lock()
	st.spending[containerID] += costMicroCents
	newTotal := st.spending[containerID]
	st.mu.Unlock()

	if st.onSpendingUpdate != nil {
		st.onSpendingUpdate(containerID, newTotal/1_000)
	}

	log.Printf("[proxy] container %s: %d input + %d output tokens (%s, %s) = %d micro-cents (total: %d milli-cents)",
		containerID, u.InputTokens, u.OutputTokens, u.Model, how, costMicroCents, newTotal/1_000)

	return act
}

// CalculateSpendingMicroCents calculates the cost in micro-cents from token counts and pricing.
func CalculateSpendingMicroCents(inputTokens, outputTokens int64, pricing ModelPricing) int64 {
	return inputTokens*pricing.InputPerToken + outputTokens*pricing.OutputPerToken
}

// stripPort removes the port suffix from a host string (e.g. "api.openai.com:8080" -> "api.openai.com").
func stripPort(host string) string {
	if h, _, err := net.SplitHostPort(host); err == nil {
		return h
	}
	return host
}

func normalizeModelName(model string) string {
	// Strip date suffixes and version details
	model = strings.ToLower(model)
	// Map known prefixes
	prefixes := []string{
		"gpt-4o-mini", "gpt-4o", "gpt-4-turbo", "gpt-4", "gpt-3.5-turbo",
		"claude-haiku-4-5", "claude-3-opus", "claude-3-sonnet", "claude-3-haiku",
	}
	for _, p := range prefixes {
		if strings.HasPrefix(model, p) {
			return p
		}
	}
	return model
}

// ConnectHandler returns an HTTP handler that handles CONNECT method for HTTPS proxying.
func (st *SpendingTracker) ConnectHandler(containerID string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodConnect {
			st.handleConnect(containerID, w, r)
			return
		}
		st.proxyHandler(containerID).ServeHTTP(w, r)
	})
}

func (st *SpendingTracker) handleConnect(containerID string, w http.ResponseWriter, r *http.Request) {
	// For CONNECT (HTTPS), we just tunnel the connection
	// We can't inspect the content, but we can block by host
	st.mu.RLock()
	budget := st.budgets[containerID]
	spent := st.spending[containerID]
	st.mu.RUnlock()

	if st.isTrackedAPI(r.Host) && budget > 0 && spent >= budget {
		http.Error(w, "spending budget exceeded", http.StatusTooManyRequests)
		return
	}

	if st.isTrackedAPI(r.Host) && st.isScopeSpendingBlocked(containerID) {
		http.Error(w, "spending limit exceeded", http.StatusTooManyRequests)
		return
	}

	destConn, err := net.Dial("tcp", r.Host)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	defer destConn.Close()

	hijacker, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "hijacking not supported", http.StatusInternalServerError)
		return
	}

	w.WriteHeader(http.StatusOK)
	clientConn, _, err := hijacker.Hijack()
	if err != nil {
		return
	}
	defer clientConn.Close()

	// Bidirectional copy
	done := make(chan struct{}, 2)
	go func() { io.Copy(destConn, clientConn); done <- struct{}{} }()
	go func() { io.Copy(clientConn, destConn); done <- struct{}{} }()
	<-done
}

// LoadPrices loads custom pricing from a JSON reader.
func (st *SpendingTracker) LoadPrices(r io.Reader) error {
	var prices map[string]ModelPricing
	data, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(data, &prices); err != nil {
		return err
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	for k, v := range prices {
		st.prices[k] = v
	}
	return nil
}

// SetResolveOverrides configures DNS resolution overrides so that requests
// to the given hostnames are routed to the specified IP addresses instead.
// This enables testing with mock API servers on localhost.
const errorDedupInterval = 5 * time.Minute

// handleUpstreamError parses upstream error responses and fires the error callback
// with deduplication (same host+error_type fires at most once per 5 minutes).
func (st *SpendingTracker) handleUpstreamError(containerID, host string, statusCode int, body []byte) {
	st.mu.RLock()
	cb := st.onUpstreamError
	st.mu.RUnlock()
	if cb == nil {
		return
	}

	host = stripPort(host)
	info := UpstreamErrorInfo{
		ContainerID: containerID,
		Host:        host,
		StatusCode:  statusCode,
	}

	// Parse known error formats
	// Anthropic: {"type":"error","error":{"type":"...","message":"..."},"request_id":"..."}
	// OpenAI: {"error":{"type":"...","message":"..."}}
	var parsed struct {
		Type      string `json:"type"`
		RequestID string `json:"request_id"`
		Error     struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &parsed) == nil && parsed.Error.Message != "" {
		info.ErrorType = parsed.Error.Type
		info.ErrorMessage = parsed.Error.Message
		info.RequestID = parsed.RequestID
	}

	// Deduplicate: same host + error type fires at most once per interval
	dedupKey := host + ":" + info.ErrorType
	st.mu.Lock()
	if last, ok := st.errorDedup[dedupKey]; ok && time.Since(last) < errorDedupInterval {
		st.mu.Unlock()
		return
	}
	st.errorDedup[dedupKey] = time.Now()
	st.mu.Unlock()

	log.Printf("[proxy] upstream error from %s (status %d): %s — %s", host, statusCode, info.ErrorType, info.ErrorMessage)
	go cb(info)
}

// SetResolveOverrides configures DNS resolution overrides so that requests
// to the given hostnames are routed to the specified IP addresses instead.
// This enables testing with mock API servers on localhost.
func (st *SpendingTracker) SetResolveOverrides(overrides map[string]string) {
	st.transport = &http.Transport{
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(addr)
			if err == nil {
				if override, ok := overrides[host]; ok {
					addr = net.JoinHostPort(override, port)
				}
			}
			return (&net.Dialer{}).DialContext(ctx, network, addr)
		},
	}
}

