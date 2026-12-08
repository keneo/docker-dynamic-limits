package api

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/keneo/docker-dynamic-limits/internal/docker"
	"github.com/keneo/docker-dynamic-limits/internal/enforcement"
	"github.com/keneo/docker-dynamic-limits/internal/events"
	"github.com/keneo/docker-dynamic-limits/internal/model"
	"github.com/keneo/docker-dynamic-limits/internal/ollama"
	"github.com/keneo/docker-dynamic-limits/internal/proxy"
	"github.com/keneo/docker-dynamic-limits/internal/store"
)

// Server is the REST API server for ddld.
type Server struct {
	store       store.DataStore
	docker      docker.DockerClient
	enforcement enforcement.EnforcementController
	proxy       proxy.SpendingProxy
	bus         *events.Bus
	ollama      *ollama.Queue
	// bids is the standing-bid book shared by the Ollama and LM Studio queues.
	bids *ollama.BidBook
	// sched is the bid queue shared by the Ollama and LM Studio queues (one
	// GPU: one request at a time); nil until an inference queue exists.
	sched      *ollama.Scheduler
	lmstudio   *ollama.Queue // LM Studio inference queue (nil when not configured)
	mux        *http.ServeMux
	configPath string

	ipMu sync.RWMutex
	// refreshMu serialises refreshIPs so an older scan never overwrites a
	// newer one; lastRefresh throttles refreshes on unknown IPs.
	refreshMu   sync.Mutex
	lastRefresh time.Time
	ipMap       map[string]string // IP → containerID
	done        chan struct{}

	webhookMu            sync.RWMutex
	errorWebhooks        []string
	keepLimitsConsistent bool

	scopedMu        sync.Mutex
	scopedListeners map[string]*scopedListener
}

type scopedListener struct {
	ID     string      `json:"id"`
	Scope  model.Scope `json:"scope"`
	Listen string      `json:"listen,omitempty"`
	Socket string      `json:"socket,omitempty"`
	server *http.Server
	ln     net.Listener
}

// NewServer creates a new API server. oq may be nil when Ollama is not configured.
// configPath is the path to persist config changes (empty to disable).
func NewServer(st store.DataStore, dc docker.DockerClient, em enforcement.EnforcementController, px proxy.SpendingProxy, bus *events.Bus, oq *ollama.Queue, configPath ...string) *Server {
	s := &Server{
		store:           st,
		docker:          dc,
		enforcement:     em,
		proxy:           px,
		bus:             bus,
		ollama:          oq,
		mux:             http.NewServeMux(),
		ipMap:           make(map[string]string),
		done:            make(chan struct{}),
		scopedListeners: make(map[string]*scopedListener),
	}
	if len(configPath) > 0 {
		s.configPath = configPath[0]
	}
	if oq != nil {
		s.bids = oq.Bids()
		s.sched = oq.Scheduler()
	} else {
		s.bids = ollama.NewBidBook(st, 0)
	}
	s.registerRoutes()
	s.refreshIPs()
	go s.ipRefreshLoop()
	if w, ok := dc.(docker.ContainerExitWatcher); ok {
		go s.watchContainerExits(w)
	}

	// Wire up upstream error callback for webhooks + events
	if st, ok := px.(*proxy.SpendingTracker); ok {
		st.SetErrorCallback(func(info proxy.UpstreamErrorInfo) {
			// Resolve container name for the webhook payload
			name := info.ContainerID
			if c, err := s.store.GetContainer(info.ContainerID); err == nil {
				name = c.Name
			}

			// Publish event
			if s.bus != nil {
				s.bus.PublishData(events.ProxyUpstreamError, info.ContainerID, events.ProxyUpstreamErrorData{
					Host:         info.Host,
					StatusCode:   info.StatusCode,
					ErrorType:    info.ErrorType,
					ErrorMessage: info.ErrorMessage,
					RequestID:    info.RequestID,
				})
			}

			// Call webhooks
			s.callErrorWebhooks(info, name)
		})
	}

	return s
}

// Stop shuts down the background IP refresh goroutine.
func (s *Server) Stop() {
	close(s.done)
}

func (s *Server) registerRoutes() {
	s.mux.HandleFunc("/containers", s.handleContainers)
	s.mux.HandleFunc("/containers/", s.handleContainer)
	s.mux.HandleFunc("/register", s.handleRegister)
	s.mux.HandleFunc("/events", s.handleEvents)
	// In-container query endpoints (container identifies itself by source IP or token)
	s.mux.HandleFunc("/usage", s.handleSelfUsage)
	s.mux.HandleFunc("/limits", s.handleSelfLimits)
	// Local inference queue endpoints (full API)
	for _, name := range inferenceProviders {
		s.mux.HandleFunc("/"+name+"/queue", s.inferenceQueueHandler(name))
		s.mux.HandleFunc("/"+name+"/models", s.inferenceModelsHandler(name))
	}
	s.mux.HandleFunc("/"+sharedInferenceName+"/queue", s.inferenceQueueHandler(sharedInferenceName))
	// Provider management
	s.mux.HandleFunc("/providers", s.handleProviders)
	// Runtime config management
	s.mux.HandleFunc("/config", s.handleConfig)
	// Global / host / scope limits
	s.mux.HandleFunc("/global-limits", s.handleGlobalLimits)
	s.mux.HandleFunc("/host-limits", s.handleGlobalLimits)
	s.mux.HandleFunc("/scope-limits", s.handleScopeLimits)
	// Freeze/unfreeze bulk operations
	s.mux.HandleFunc("/freeze-all", s.handleFreezeAll)
	s.mux.HandleFunc("/unfreeze-all", s.handleUnfreezeAll)
	// Segment management
	s.mux.HandleFunc("/segments", s.handleSegments)
	s.mux.HandleFunc("/segments/", s.handleSegmentRoutes)
	// Scoped listeners management
	s.mux.HandleFunc("/scoped-listeners", s.handleScopedListeners)
	s.mux.HandleFunc("/scoped-listeners/", s.handleScopedListenerByID)
	// API documentation
	s.mux.HandleFunc("/docs", s.handleDocs)
}

// Handler returns the HTTP handler (full API).
func (s *Server) Handler() http.Handler {
	return s.mux
}

// ReadOnlyHandler returns an HTTP handler with only read-only, guest-facing routes.
// This is intended for the TCP listener that containers can reach.
// Container identification is done via source IP resolution.
func (s *Server) ReadOnlyHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/containers", s.handleContainersReadOnly)
	mux.HandleFunc("/events", s.handleEvents)
	mux.HandleFunc("/usage", s.handleSelfUsageByIP)
	mux.HandleFunc("/limits", s.handleSelfLimitsByIP)
	// Local inference container-facing endpoints (identified by source IP)
	for _, name := range inferenceProviders {
		mux.HandleFunc("/"+name+"/queue", s.inferenceQueueHandler(name))
		mux.HandleFunc("/"+name+"/models", s.inferenceModelsHandler(name))
		mux.HandleFunc("/"+name+"/bid", s.inferenceBidByIPHandler(name))
	}
	mux.HandleFunc("/"+sharedInferenceName+"/bid", s.inferenceBidByIPHandler(sharedInferenceName))
	mux.HandleFunc("/"+sharedInferenceName+"/queue", s.inferenceQueueHandler(sharedInferenceName))
	mux.HandleFunc("/docs", s.handleDocs)
	return mux
}

func (s *Server) handleContainersReadOnly(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	s.handleContainers(w, r)
}

// handleGlobalLimits handles GET and PUT for /global-limits.
func (s *Server) handleGlobalLimits(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		limits, err := s.store.GetAllScopeLimits(model.ScopeHost)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		writeJSON(w, limits)

	case http.MethodPut:
		var req struct {
			Type      string `json:"type"`
			Value     int64  `json:"value"`
			Operation string `json:"operation"` // "set", "increase", "decrease"
		}
		dec := json.NewDecoder(r.Body)
		dec.DisallowUnknownFields()
		if err := dec.Decode(&req); err != nil {
			writeError(w, http.StatusBadRequest, fmt.Errorf("invalid request: %w", err))
			return
		}

		lt := model.LimitType(req.Type)
		oldValue, _ := s.store.GetScopeLimit(model.ScopeHost, lt)
		var newValue int64

		op := req.Operation
		if op == "" {
			op = "set"
		}

		switch op {
		case "set":
			newValue = req.Value
		case "increase":
			newValue = oldValue + req.Value
		case "decrease":
			newValue = oldValue - req.Value
			if newValue < 0 {
				newValue = 0
			}
		default:
			writeError(w, http.StatusBadRequest, fmt.Errorf("invalid operation: %s", req.Operation))
			return
		}

		// Keep-limits-consistent validation for global limit decrease/set-lower
		if s.keepLimitsConsistent && op != "increase" {
			sumLimits := s.sumContainerLimits(lt, "")
			// Factor in accumulated usage from removed containers
			if accum, err := s.store.GetScopeUsageAccum(model.ScopeHost); err == nil {
				sumLimits += accum[lt]
			}
			if sumLimits > 0 && newValue < sumLimits {
				writeJSON400(w, map[string]interface{}{
					"error":     fmt.Sprintf("global %s limit cannot be less than sum of per-container limits + accumulated usage from removed containers (%d); min value: %d", lt, sumLimits, sumLimits),
					"min_value": sumLimits,
				})
				return
			}
		}

		if err := s.store.SetScopeLimit(model.ScopeHost, lt, newValue); err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}

		if s.bus != nil {
			s.bus.PublishData(events.LimitChange, "", events.LimitChangeData{
				LimitType: req.Type,
				OldValue:  oldValue,
				NewValue:  newValue,
				Operation: op,
			})
		}

		writeJSON(w, map[string]interface{}{
			"type":      req.Type,
			"value":     newValue,
			"old_value": oldValue,
			"operation": op,
			"applied":   "full",
		})

	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// handleScopeLimits delegates to handleGlobalLimits for now (scope query param
// defaults to host). Future scopes can be dispatched here.
func (s *Server) handleScopeLimits(w http.ResponseWriter, r *http.Request) {
	scope := r.URL.Query().Get("scope")
	if scope == "" || scope == "host" {
		s.handleGlobalLimits(w, r)
		return
	}
	writeError(w, http.StatusBadRequest, fmt.Errorf("unsupported scope: %s", scope))
}

// --- Container management ---

func (s *Server) handleContainers(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	containers, err := s.store.ListContainers()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}

	var statuses []model.ContainerStatus
	for _, c := range containers {
		status := s.buildStatus(c)
		statuses = append(statuses, status)
	}

	// Build global status
	globalLimits, _ := s.store.GetAllScopeLimits(model.ScopeHost)
	globalUsage := make(map[model.LimitType]int64)
	for _, cs := range statuses {
		for lt, v := range cs.Usage {
			globalUsage[lt] += v
		}
	}
	// Add accumulated usage from removed containers
	if accum, err := s.store.GetScopeUsageAccum(model.ScopeHost); err == nil {
		for lt, v := range accum {
			globalUsage[lt] += v
		}
	}

	hostEnforced := s.enforcement.GetScopeEnforced(model.ScopeHost)
	writeJSON(w, map[string]interface{}{
		"containers": statuses,
		// Backward-compatible global_* fields
		"global_limits":   globalLimits,
		"global_usage":    globalUsage,
		"global_enforced": hostEnforced,
		// New host_* aliases
		"host_limits":   globalLimits,
		"host_usage":    globalUsage,
		"host_enforced": hostEnforced,
	})
}

func (s *Server) handleRegister(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var req struct {
		ContainerID string `json:"container_id"`
		SegmentID   string `json:"segment_id,omitempty"`
	}
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, fmt.Errorf("invalid request: %w", err))
		return
	}
	if req.ContainerID == "" {
		writeError(w, http.StatusBadRequest, fmt.Errorf("container_id required"))
		return
	}

	// Validate segment if provided
	if req.SegmentID != "" {
		if _, err := s.store.GetSegment(req.SegmentID); err != nil {
			writeError(w, http.StatusNotFound, fmt.Errorf("segment %q not found", req.SegmentID))
			return
		}
	}

	// Inspect the Docker container to validate it exists
	ctx := context.Background()
	info, err := s.docker.InspectContainer(ctx, req.ContainerID)
	if err != nil {
		writeError(w, http.StatusNotFound, fmt.Errorf("container not found: %w", err))
		return
	}

	name := strings.TrimPrefix(info.Name, "/")

	c, err := s.store.RegisterContainer(info.ID, name)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}

	// Assign to segment if specified
	if req.SegmentID != "" {
		if err := s.store.SetContainerSegment(c.ID, &req.SegmentID); err != nil {
			log.Printf("[api] warning: failed to assign container to segment: %v", err)
		} else {
			c.SegmentID = req.SegmentID
			if st, ok := s.proxy.(*proxy.SpendingTracker); ok {
				st.SetContainerScope(c.ID, model.SegmentScope(req.SegmentID))
			}
			if s.bus != nil {
				s.bus.PublishData(events.ContainerAssign, c.ID, events.ContainerAssignData{
					SegmentID: req.SegmentID,
				})
			}
		}
	}

	// Start enforcement
	s.enforcement.StartContainer(c.ID, c.DockerID)

	if s.bus != nil {
		s.bus.PublishData(events.ContainerRegister, c.ID, events.ContainerRegisterData{
			DockerID: c.DockerID,
			Name:     name,
		})
	}

	// Set up spending proxy — preserve existing spending/budget on re-register
	var proxyAddr string
	if s.proxy != nil {
		budget, _ := s.store.GetLimit(c.ID, model.LimitSpending)
		spending, _ := s.store.GetUsage(c.ID, model.LimitSpending)
		var err error
		proxyAddr, err = s.proxy.RegisterContainer(c.ID, budget, spending)
		if err != nil {
			log.Printf("[api] warning: failed to start proxy for %s: %v", c.ID, err)
		} else {
			log.Printf("[api] proxy for %s available at %s (spending: %d, budget: %d)", c.ID, proxyAddr, spending, budget)
		}
	}

	// Map the container's IP now: Docker may have given it the IP of a
	// container removed moments ago, which must not be billed for it.
	s.refreshIPs()

	writeJSON(w, map[string]interface{}{
		"id":                 c.ID,
		"docker_id":          c.DockerID,
		"name":               c.Name,
		"registered_at":      c.RegisteredAt,
		"proxy_addr":         proxyAddr,
		"ollama_available":   s.ollama != nil,
		"lmstudio_available": s.lmstudio != nil,
	})
}

func (s *Server) handleContainer(w http.ResponseWriter, r *http.Request) {
	// Parse: /containers/{id}, /containers/{id}/limits, /containers/{id}/usage, /containers/{id}/clone
	path := strings.TrimPrefix(r.URL.Path, "/containers/")
	parts := strings.SplitN(path, "/", 2)
	containerQuery := parts[0]

	containerID, err := s.store.ResolveContainerID(containerQuery)
	if err != nil {
		writeError(w, http.StatusNotFound, err)
		return
	}

	if len(parts) == 1 {
		s.handleContainerInfo(w, r, containerID)
		return
	}

	sub := parts[1]
	switch {
	case sub == "limits":
		s.handleLimits(w, r, containerID)
	case sub == "usage":
		s.handleUsage(w, r, containerID)
	case sub == "clone":
		s.handleClone(w, r, containerID)
	case sub == "ollama/bid", sub == "lmstudio/bid", sub == "inference/bid":
		s.handleInferenceBidForContainer(w, r, strings.TrimSuffix(sub, "/bid"), containerID)
	case sub == "ollama/queue", sub == "lmstudio/queue", sub == "inference/queue":
		s.handleInferenceCancelForContainer(w, r, strings.TrimSuffix(sub, "/queue"), containerID)
	case sub == "activity":
		s.handleActivity(w, r, containerID)
	case sub == "freeze":
		s.handleFreeze(w, r, containerID)
	case sub == "unfreeze":
		s.handleUnfreeze(w, r, containerID)
	default:
		http.NotFound(w, r)
	}
}

func (s *Server) handleContainerInfo(w http.ResponseWriter, r *http.Request, containerID string) {
	if r.Method != http.MethodGet && r.Method != http.MethodDelete {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	if r.Method == http.MethodDelete {
		s.enforcement.StopContainer(containerID, "removed via API")
		for _, name := range inferenceProviders {
			if q := s.inferenceQueue(name); q != nil {
				q.RemoveContainer(containerID)
			}
		}
		if err := s.store.RemoveContainer(containerID); err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		s.refreshIPs()
		if s.bus != nil {
			s.bus.PublishData(events.ContainerRemove, containerID, events.ContainerRemoveData{})
		}
		writeJSON(w, map[string]string{"status": "removed"})
		return
	}

	c, err := s.store.GetContainer(containerID)
	if err != nil {
		writeError(w, http.StatusNotFound, err)
		return
	}
	status := s.buildStatus(*c)
	// Include proxy activity in the response
	var activity []proxy.ProxyActivity
	if s.proxy != nil {
		activity = s.proxy.GetActivity(containerID)
	}
	writeJSON(w, map[string]interface{}{
		"container":  status.Container,
		"limits":     status.Limits,
		"usage":      status.Usage,
		"enforced":   status.Enforced,
		"state":      status.State,
		"proxy_addr": status.ProxyAddr,
		"frozen":     status.Frozen,
		"activity":   activity,
	})
}

func (s *Server) handleLimits(w http.ResponseWriter, r *http.Request, containerID string) {
	switch r.Method {
	case http.MethodGet:
		limits, err := s.store.GetAllLimits(containerID)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		writeJSON(w, limits)

	case http.MethodPut:
		var req struct {
			Type      string `json:"type"`
			Value     int64  `json:"value"`
			Operation string `json:"operation"` // "set", "increase", "decrease"
		}
		dec := json.NewDecoder(r.Body)
		dec.DisallowUnknownFields()
		if err := dec.Decode(&req); err != nil {
			writeError(w, http.StatusBadRequest, fmt.Errorf("invalid request: %w", err))
			return
		}

		lt := model.LimitType(req.Type)
		oldValue, _ := s.store.GetLimit(containerID, lt)
		var newValue int64

		op := req.Operation
		if op == "" {
			op = "set"
		}

		switch op {
		case "set":
			newValue = req.Value
		case "increase":
			newValue = oldValue + req.Value
		case "decrease":
			newValue = oldValue - req.Value
			if newValue < 0 {
				newValue = 0
			}
		default:
			writeError(w, http.StatusBadRequest, fmt.Errorf("invalid operation: %s", req.Operation))
			return
		}

		// Keep-limits-consistent validation
		applied := "full"
		requestedValue := newValue
		var reason string
		if s.keepLimitsConsistent && op != "decrease" {
			globalLimit, _ := s.store.GetScopeLimit(model.ScopeHost, lt)
			if globalLimit > 0 {
				sumOther := s.sumContainerLimits(lt, containerID)
				// Factor in accumulated usage from removed containers
				if accum, err := s.store.GetScopeUsageAccum(model.ScopeHost); err == nil {
					sumOther += accum[lt]
				}
				maxAllowed := globalLimit - sumOther
				if maxAllowed < 0 {
					maxAllowed = 0
				}
				if newValue > maxAllowed {
					if op == "increase" {
						maxIncrease := maxAllowed - oldValue
						if maxIncrease < 0 {
							maxIncrease = 0
						}
						writeJSON400(w, map[string]interface{}{
							"error":        fmt.Sprintf("would exceed global %s limit (%d); max increase: %d", lt, globalLimit, maxIncrease),
							"max_increase": maxIncrease,
						})
						return
					}
					// op == "set": auto-cap
					applied = "partial"
					reason = fmt.Sprintf("capped to stay within global limit (%d available)", maxAllowed)
					newValue = maxAllowed
				}
			}
		}

		if err := s.store.SetLimit(containerID, lt, newValue); err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}

		// Apply RAM limit immediately via Docker
		if lt == model.LimitRAM {
			c, err := s.store.GetContainer(containerID)
			if err == nil {
				ctx := context.Background()
				s.docker.UpdateMemoryLimit(ctx, c.DockerID, newValue)
			}
		}

		// Update spending budget in proxy
		if lt == model.LimitSpending && s.proxy != nil {
			s.proxy.UpdateBudget(containerID, newValue)
		}

		s.enforcement.NotifyLimitChanged(containerID)

		if s.bus != nil {
			s.bus.PublishData(events.LimitChange, containerID, events.LimitChangeData{
				LimitType: req.Type,
				OldValue:  oldValue,
				NewValue:  newValue,
				Operation: op,
			})
		}

		resp := map[string]interface{}{
			"type":      req.Type,
			"value":     newValue,
			"old_value": oldValue,
			"operation": op,
			"applied":   applied,
		}
		if applied == "partial" {
			resp["requested_value"] = requestedValue
			resp["reason"] = reason
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(209)
			json.NewEncoder(w).Encode(resp)
		} else {
			writeJSON(w, resp)
		}

	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (s *Server) handleUsage(w http.ResponseWriter, r *http.Request, containerID string) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	usage, err := s.store.GetAllUsage(containerID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, usage)
}

func (s *Server) handleClone(w http.ResponseWriter, r *http.Request, containerID string) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var req struct {
		Name string `json:"name"`
	}
	json.NewDecoder(r.Body).Decode(&req)

	c, err := s.store.GetContainer(containerID)
	if err != nil {
		writeError(w, http.StatusNotFound, err)
		return
	}

	ctx := context.Background()
	newDockerID, err := s.docker.CloneContainer(ctx, c.DockerID, req.Name)
	if err != nil {
		writeError(w, http.StatusInternalServerError, fmt.Errorf("clone failed: %w", err))
		return
	}

	// Inspect the new container
	info, err := s.docker.InspectContainer(ctx, newDockerID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}

	name := strings.TrimPrefix(info.Name, "/")
	newContainer, err := s.store.RegisterContainer(info.ID, name)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}

	// Copy limits from source, reset usage
	if err := s.store.CopyLimits(containerID, newContainer.ID); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}

	// Start enforcement for the clone
	s.enforcement.StartContainer(newContainer.ID, newContainer.DockerID)

	if s.bus != nil {
		s.bus.PublishData(events.ContainerRegister, newContainer.ID, events.ContainerRegisterData{
			DockerID: newContainer.DockerID,
			Name:     name,
		})
	}

	writeJSON(w, newContainer)
}

// --- In-container self-query endpoints ---

func (s *Server) handleSelfUsage(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	containerID := s.resolveContainerFromRequest(r)
	if containerID == "" {
		writeError(w, http.StatusBadRequest, fmt.Errorf("cannot identify container; use ?id=<container_id> or X-Container-ID header"))
		return
	}

	usage, err := s.store.GetAllUsage(containerID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}

	limits, err := s.store.GetAllLimits(containerID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}

	writeJSON(w, map[string]interface{}{
		"usage":  usage,
		"limits": limits,
	})
}

func (s *Server) handleSelfLimits(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	containerID := s.resolveContainerFromRequest(r)
	if containerID == "" {
		writeError(w, http.StatusBadRequest, fmt.Errorf("cannot identify container; use ?id=<container_id> or X-Container-ID header"))
		return
	}

	limits, err := s.store.GetAllLimits(containerID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}

	writeJSON(w, limits)
}

func (s *Server) ipRefreshLoop() {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-s.done:
			return
		case <-ticker.C:
			s.refreshIPs()
		}
	}
}

// watchContainerExits refreshes the IP map as soon as a container stops, is
// removed or leaves a network, so its IP, which Docker may hand to a new
// container, no longer identifies it.
func (s *Server) watchContainerExits(w docker.ContainerExitWatcher) {
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		<-s.done
		cancel()
	}()
	w.WatchContainerExits(ctx, func(string) { s.refreshIPs() })
}

// refreshIPs rebuilds the IP → container map from Docker. It runs every 5
// seconds, when a container exits, on register and removal, and (throttled)
// when a request comes from an unknown IP.
func (s *Server) refreshIPs() {
	s.refreshMu.Lock()
	defer s.refreshMu.Unlock()
	s.lastRefresh = time.Now()
	containers, err := s.store.ListContainers()
	if err != nil {
		log.Printf("[api] refreshIPs: list containers: %v", err)
		return
	}
	newMap := make(map[string]string, len(containers))
	ctx := context.Background()
	for _, c := range containers {
		ip, err := s.docker.ContainerIP(ctx, c.DockerID)
		if err != nil {
			continue
		}
		newMap[ip] = c.ID
	}
	s.ipMu.Lock()
	s.ipMap = newMap
	s.ipMu.Unlock()
}

func (s *Server) lookupIP(ip string) string {
	s.ipMu.RLock()
	defer s.ipMu.RUnlock()
	return s.ipMap[ip]
}

// resolveContainerByIP returns the container with the given IP. An unknown
// IP triggers a fresh scan (at most once a second), so a container that has
// just started or been registered is found without waiting for the next
// periodic refresh.
func (s *Server) resolveContainerByIP(ip string) string {
	if id := s.lookupIP(ip); id != "" {
		return id
	}
	s.refreshMu.Lock()
	recent := time.Since(s.lastRefresh) < time.Second
	s.refreshMu.Unlock()
	if recent {
		return ""
	}
	s.refreshIPs()
	return s.lookupIP(ip)
}

// ResolveContainerByIP is the public version for use by the shared proxy.
func (s *Server) ResolveContainerByIP(ip string) string {
	return s.resolveContainerByIP(ip)
}

func extractIP(remoteAddr string) string {
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		return remoteAddr
	}
	return host
}

func (s *Server) handleSelfUsageByIP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	ip := extractIP(r.RemoteAddr)
	containerID := s.resolveContainerByIP(ip)
	if containerID == "" {
		writeError(w, http.StatusForbidden, fmt.Errorf("unknown container"))
		return
	}

	usage, err := s.store.GetAllUsage(containerID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}

	limits, err := s.store.GetAllLimits(containerID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}

	writeJSON(w, map[string]interface{}{
		"usage":  usage,
		"limits": limits,
	})
}

func (s *Server) handleSelfLimitsByIP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	ip := extractIP(r.RemoteAddr)
	containerID := s.resolveContainerByIP(ip)
	if containerID == "" {
		writeError(w, http.StatusForbidden, fmt.Errorf("unknown container"))
		return
	}

	limits, err := s.store.GetAllLimits(containerID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}

	writeJSON(w, limits)
}

func (s *Server) resolveContainerFromRequest(r *http.Request) string {
	// Try query parameter
	if id := r.URL.Query().Get("id"); id != "" {
		resolved, err := s.store.ResolveContainerID(id)
		if err == nil {
			return resolved
		}
	}
	// Try header
	if id := r.Header.Get("X-Container-ID"); id != "" {
		resolved, err := s.store.ResolveContainerID(id)
		if err == nil {
			return resolved
		}
	}
	return ""
}

func (s *Server) handleActivity(w http.ResponseWriter, r *http.Request, containerID string) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var activity []proxy.ProxyActivity
	if s.proxy != nil {
		activity = s.proxy.GetActivity(containerID)
	}
	if activity == nil {
		activity = []proxy.ProxyActivity{}
	}
	writeJSON(w, activity)
}

func (s *Server) buildStatus(c model.Container) model.ContainerStatus {
	limits, _ := s.store.GetAllLimits(c.ID)
	usage, _ := s.store.GetAllUsage(c.ID)
	enforced := s.enforcement.GetEnforced(c.ID)

	state := "deleted"
	ctx := context.Background()
	info, err := s.docker.InspectContainer(ctx, c.DockerID)
	if err == nil {
		switch {
		case info.State.Paused:
			state = "paused"
		case info.State.Running:
			state = "running"
		default:
			state = "exited"
		}
	}

	var proxyAddr string
	if s.proxy != nil {
		proxyAddr = s.proxy.GetProxyAddr(c.ID)
	}

	return model.ContainerStatus{
		Container: c,
		Limits:    limits,
		Usage:     usage,
		Enforced:  enforced,
		State:     state,
		ProxyAddr: proxyAddr,
		Frozen:    s.enforcement.IsFrozen(c.ID),
	}
}

// --- Local inference queue endpoints (Ollama, LM Studio) ---

// inferenceProviders lists the local inference providers served by bid queues.
var inferenceProviders = []string{"ollama", "lmstudio"}

// sharedInferenceName is the provider-neutral name of the bid and queue
// endpoints (/inference/bid, /inference/queue, /containers/{id}/inference/...).
const sharedInferenceName = "inference"

// inferenceQueue returns the queue for a provider, or nil when not configured.
func (s *Server) inferenceQueue(name string) *ollama.Queue {
	switch name {
	case "ollama":
		return s.ollama
	case "lmstudio":
		return s.lmstudio
	}
	return nil
}

// SetLMStudioQueue attaches the LM Studio queue created at daemon startup.
func (s *Server) SetLMStudioQueue(q *ollama.Queue) {
	s.lmstudio = q
}

// SetScheduler sets the scheduler shared by the inference queues (the one
// the startup queues were created with); lazily created queues use it too.
func (s *Server) SetScheduler(sc *ollama.Scheduler) {
	if sc != nil {
		s.sched = sc
	}
}

// scheduler returns the shared inference scheduler, creating it on first use.
func (s *Server) scheduler() *ollama.Scheduler {
	if s.sched == nil {
		s.sched = ollama.NewScheduler(50)
	}
	return s.sched
}

// queueCanceller is what DELETE .../queue acts on: one provider's queue
// (cancels only that provider's request) or the shared scheduler (any).
type queueCanceller interface {
	CancelEntry(containerID string) bool
}

// inferenceQueueTarget returns the status source and canceller for
// /{name}/queue, or false when not configured. Provider queues report the
// whole shared queue.
func (s *Server) inferenceQueueTarget(name string) (func() ollama.QueueStatusResponse, queueCanceller, bool) {
	if name == sharedInferenceName {
		if s.sched == nil {
			return nil, nil, false
		}
		return s.sched.Status, s.sched, true
	}
	q := s.inferenceQueue(name)
	if q == nil {
		return nil, nil, false
	}
	return q.QueueStatus, q, true
}

// SetBidBook sets the bid book shared by the inference queues (the one the
// startup queues were created with); lazily created queues use it too.
func (s *Server) SetBidBook(b *ollama.BidBook) {
	if b != nil {
		s.bids = b
	}
}

// cancelInferencePending cancels a frozen container's pending and active
// requests in every inference queue (bids are kept).
func (s *Server) cancelInferencePending(containerID string) {
	for _, name := range inferenceProviders {
		if q := s.inferenceQueue(name); q != nil {
			q.CancelAllPending(containerID)
		}
	}
}

func notConfigured(w http.ResponseWriter, name string) {
	writeError(w, http.StatusNotFound, fmt.Errorf("%s not configured", name))
}

// inferenceQueueHandler serves GET /{name}/queue (status of the whole shared
// queue, every entry with its provider) and DELETE /{name}/queue (cancel the
// caller's pending request: for a provider name only one made through that
// provider, for "inference" any; the caller is identified by source IP).
func (s *Server) inferenceQueueHandler(name string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		status, q, ok := s.inferenceQueueTarget(name)
		if !ok {
			notConfigured(w, name)
			return
		}
		switch r.Method {
		case http.MethodGet:
			writeJSON(w, status())
		case http.MethodDelete:
			containerID := s.resolveContainerByIP(extractIP(r.RemoteAddr))
			if containerID == "" {
				writeError(w, http.StatusForbidden, fmt.Errorf("unknown container"))
				return
			}
			writeJSON(w, map[string]interface{}{"cancelled": q.CancelEntry(containerID)})
		default:
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		}
	}
}

func (s *Server) inferenceModelsHandler(name string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		q := s.inferenceQueue(name)
		if q == nil {
			notConfigured(w, name)
			return
		}
		writeJSON(w, map[string]interface{}{
			"models": q.AllowedModels(),
		})
	}
}

// serveBid serves GET/PUT of a container's standing bid. The bid is shared
// by Ollama and LM Studio, whichever endpoint is used.
func (s *Server) serveBid(w http.ResponseWriter, r *http.Request, containerID string) {
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, map[string]interface{}{
			"bid": s.bids.Get(containerID),
		})
	case http.MethodPut:
		var req struct {
			Bid int64 `json:"bid"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeError(w, http.StatusBadRequest, err)
			return
		}
		s.bids.Set(containerID, req.Bid)
		writeJSON(w, map[string]interface{}{
			"bid": req.Bid,
		})
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// handleInferenceBidForContainer serves /containers/{id}/{name}/bid, where
// name is "ollama", "lmstudio" (404 unless configured) or "inference".
func (s *Server) handleInferenceBidForContainer(w http.ResponseWriter, r *http.Request, name, containerID string) {
	if name != sharedInferenceName && s.inferenceQueue(name) == nil {
		notConfigured(w, name)
		return
	}
	s.serveBid(w, r, containerID)
}

func (s *Server) handleInferenceCancelForContainer(w http.ResponseWriter, r *http.Request, name, containerID string) {
	_, q, ok := s.inferenceQueueTarget(name)
	if !ok {
		notConfigured(w, name)
		return
	}
	if r.Method != http.MethodDelete {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	writeJSON(w, map[string]interface{}{
		"cancelled": q.CancelEntry(containerID),
	})
}

// inferenceBidByIPHandler serves GET/PUT /{provider}/bid for the calling
// container, identified by source IP.
func (s *Server) inferenceBidByIPHandler(name string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if name != sharedInferenceName && s.inferenceQueue(name) == nil {
			notConfigured(w, name)
			return
		}
		containerID := s.resolveContainerByIP(extractIP(r.RemoteAddr))
		if containerID == "" {
			writeError(w, http.StatusForbidden, fmt.Errorf("unknown container"))
			return
		}
		s.serveBid(w, r, containerID)
	}
}

// --- Provider management ---

func (s *Server) handleProviders(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		// Return provider enabled states
		result := map[string]interface{}{
			"ollama_available":   s.ollama != nil,
			"lmstudio_available": s.lmstudio != nil,
		}
		if st, ok := s.proxy.(*proxy.SpendingTracker); ok {
			result["enabled"] = st.GetEnabledHosts()
		}
		writeJSON(w, result)
	case http.MethodPut:
		st, ok := s.proxy.(*proxy.SpendingTracker)
		if !ok {
			writeError(w, http.StatusNotImplemented, fmt.Errorf("provider management not available"))
			return
		}
		var req map[string]bool
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeError(w, http.StatusBadRequest, err)
			return
		}
		for host, enabled := range req {
			st.EnableHost(host, enabled)
		}
		writeJSON(w, map[string]interface{}{
			"enabled": st.GetEnabledHosts(),
		})
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// --- Runtime config management ---

func (s *Server) handleConfig(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, s.buildConfigResponse())
	case http.MethodPut:
		st, ok := s.proxy.(*proxy.SpendingTracker)
		if !ok {
			writeError(w, http.StatusNotImplemented, fmt.Errorf("config management not available"))
			return
		}
		var req map[string]interface{}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeError(w, http.StatusBadRequest, err)
			return
		}
		if err := s.applyConfig(st, req); err != nil {
			writeError(w, http.StatusBadRequest, err)
			return
		}
		s.persistConfig(req)
		writeJSON(w, s.buildConfigResponse())
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (s *Server) buildConfigResponse() map[string]interface{} {
	result := map[string]interface{}{}

	if st, ok := s.proxy.(*proxy.SpendingTracker); ok {
		enabled := st.GetEnabledHosts()
		result["anthropic_enabled"] = enabled["api.anthropic.com"]
		result["openai_enabled"] = enabled["api.openai.com"]
		result["ollama_enabled"] = enabled["ollama"]
		result["lmstudio_enabled"] = enabled["lmstudio"]
		result["anthropic_key_set"] = st.HasAPIKey("api.anthropic.com")
		result["openai_key_set"] = st.HasAPIKey("api.openai.com")
		result["openrouter_enabled"] = enabled[proxy.OpenRouterHost]
		result["openrouter_key_set"] = st.HasAPIKey(proxy.OpenRouterHost)
	}

	for _, name := range inferenceProviders {
		if q := s.inferenceQueue(name); q != nil {
			cfg := q.GetConfig()
			result[name+"_url"] = cfg.OllamaURL
			result[name+"_models"] = cfg.AllowedModels
			result[name+"_queue_size"] = cfg.MaxQueueSize
			result[name+"_timeout"] = cfg.RequestTimeout.String()
			result[name+"_default_bid"] = cfg.DefaultBid
		}
	}
	result["inference_default_bid"] = s.bids.Default()
	if s.sched != nil {
		result["inference_queue_size"] = s.sched.MaxSize()
	}

	s.webhookMu.RLock()
	result["error_webhooks"] = s.errorWebhooks
	s.webhookMu.RUnlock()

	result["keep_limits_consistent"] = s.keepLimitsConsistent

	return result
}

func (s *Server) applyConfig(st *proxy.SpendingTracker, req map[string]interface{}) error {
	// Process provider URLs first so lazy init happens before their other keys
	for _, name := range inferenceProviders {
		urlVal, ok := req[name+"_url"]
		if !ok {
			continue
		}
		str, ok := urlVal.(string)
		if !ok {
			return fmt.Errorf("%s_url: expected string", name)
		}
		if q := s.inferenceQueue(name); q == nil {
			s.initInference(name, str, st)
		} else {
			q.SetOllamaURL(str)
		}
		// The key stays in req (a no-op in the loop below) so that
		// persistConfig saves it.
	}

	for key, val := range req {
		switch key {
		case "anthropic_enabled":
			b, ok := val.(bool)
			if !ok {
				return fmt.Errorf("anthropic_enabled: expected bool")
			}
			st.EnableHost("api.anthropic.com", b)
		case "openai_enabled":
			b, ok := val.(bool)
			if !ok {
				return fmt.Errorf("openai_enabled: expected bool")
			}
			st.EnableHost("api.openai.com", b)
		case "openrouter_enabled":
			b, ok := val.(bool)
			if !ok {
				return fmt.Errorf("openrouter_enabled: expected bool")
			}
			st.EnableHost(proxy.OpenRouterHost, b)
		case "openrouter_key":
			keyVal, ok := val.(string)
			if !ok {
				return fmt.Errorf("openrouter_key: expected string")
			}
			st.SetAPIKey(proxy.OpenRouterHost, keyVal)
			// Setting a key enables OpenRouter unless it was explicitly
			// disabled (or is being set in the same request).
			if _, explicit := req["openrouter_enabled"]; !explicit && keyVal != "" {
				if _, known := st.GetEnabledHosts()[proxy.OpenRouterHost]; !known {
					st.EnableHost(proxy.OpenRouterHost, true)
				}
			}
		case "ollama_enabled", "lmstudio_enabled":
			b, ok := val.(bool)
			if !ok {
				return fmt.Errorf("%s: expected bool", key)
			}
			st.EnableHost(strings.TrimSuffix(key, "_enabled"), b)
		case "anthropic_key":
			keyVal, ok := val.(string)
			if !ok {
				return fmt.Errorf("anthropic_key: expected string")
			}
			st.SetAPIKey("api.anthropic.com", keyVal)
		case "openai_key":
			keyVal, ok := val.(string)
			if !ok {
				return fmt.Errorf("openai_key: expected string")
			}
			st.SetAPIKey("api.openai.com", keyVal)
		case "inference_default_bid", "ollama_default_bid", "lmstudio_default_bid":
			// One default bid shared by Ollama and LM Studio; the
			// per-provider keys are aliases.
			n, ok := val.(float64)
			if !ok {
				return fmt.Errorf("%s: expected number", key)
			}
			s.bids.SetDefault(int64(n))
		case "inference_queue_size":
			// One queue shared by Ollama and LM Studio; the per-provider
			// queue_size keys are aliases.
			n, ok := val.(float64)
			if !ok {
				return fmt.Errorf("%s: expected number", key)
			}
			s.scheduler().SetMaxSize(int(n))
		case "ollama_models", "ollama_queue_size", "ollama_timeout",
			"lmstudio_models", "lmstudio_queue_size", "lmstudio_timeout":
			name, setting, _ := strings.Cut(key, "_")
			if err := s.applyInferenceSetting(name, setting, val); err != nil {
				return fmt.Errorf("%s: %w", key, err)
			}
		case "ollama_url", "lmstudio_url":
			// Handled before the loop (lazy init)
		case "error_webhooks":
			arr, ok := val.([]interface{})
			if !ok {
				return fmt.Errorf("error_webhooks: expected array of strings")
			}
			urls := make([]string, 0, len(arr))
			for _, v := range arr {
				u, ok := v.(string)
				if !ok {
					return fmt.Errorf("error_webhooks: expected array of strings")
				}
				urls = append(urls, u)
			}
			s.webhookMu.Lock()
			s.errorWebhooks = urls
			s.webhookMu.Unlock()
			log.Printf("[api] error webhooks configured: %v", urls)
		case "keep_limits_consistent":
			b, ok := val.(bool)
			if !ok {
				return fmt.Errorf("keep_limits_consistent: expected bool")
			}
			if b {
				// Validate that current limits are consistent before enabling
				if err := s.validateCurrentLimitsConsistent(); err != nil {
					return fmt.Errorf("cannot enable keep_limits_consistent: %s", err.Error())
				}
			}
			s.keepLimitsConsistent = b
			log.Printf("[api] keep_limits_consistent = %v", b)
		default:
			return fmt.Errorf("unknown config key: %s", key)
		}
	}
	return nil
}

// persistConfig merges the given config keys into the persisted config file.
func (s *Server) persistConfig(updates map[string]interface{}) {
	if s.configPath == "" {
		return
	}

	existing := make(map[string]interface{})
	if data, err := os.ReadFile(s.configPath); err == nil {
		json.Unmarshal(data, &existing)
	}
	for k, v := range updates {
		existing[k] = v
	}
	data, err := json.MarshalIndent(existing, "", "  ")
	if err != nil {
		log.Printf("[api] error marshaling config: %v", err)
		return
	}
	if err := os.MkdirAll(filepath.Dir(s.configPath), 0755); err != nil {
		log.Printf("[api] error creating config dir: %v", err)
		return
	}
	if err := os.WriteFile(s.configPath, data, 0600); err != nil {
		log.Printf("[api] error writing config file: %v", err)
	}
}

// LoadPersistedConfig reads the config file and applies it via applyConfig.
func (s *Server) LoadPersistedConfig() {
	if s.configPath == "" {
		return
	}
	data, err := os.ReadFile(s.configPath)
	if err != nil {
		return // file doesn't exist yet — nothing to load
	}
	var cfg map[string]interface{}
	if err := json.Unmarshal(data, &cfg); err != nil {
		log.Printf("[api] error parsing persisted config: %v", err)
		return
	}
	st, ok := s.proxy.(*proxy.SpendingTracker)
	if !ok {
		return
	}
	if err := s.applyConfig(st, cfg); err != nil {
		log.Printf("[api] error applying persisted config: %v", err)
	} else {
		log.Printf("[api] loaded persisted config from %s", s.configPath)
	}
}

// --- Error Webhooks ---

func (s *Server) callErrorWebhooks(info proxy.UpstreamErrorInfo, containerName string) {
	s.webhookMu.RLock()
	urls := make([]string, len(s.errorWebhooks))
	copy(urls, s.errorWebhooks)
	s.webhookMu.RUnlock()

	if len(urls) == 0 {
		return
	}

	payload := map[string]interface{}{
		"type":           "proxy_upstream_error",
		"timestamp":      time.Now().UTC().Format(time.RFC3339),
		"container_id":   info.ContainerID,
		"container_name": containerName,
		"host":           info.Host,
		"status_code":    info.StatusCode,
		"error_type":     info.ErrorType,
		"error_message":  info.ErrorMessage,
		"request_id":     info.RequestID,
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return
	}

	client := &http.Client{Timeout: 5 * time.Second}
	for _, u := range urls {
		go func(url string) {
			resp, err := client.Post(url, "application/json", strings.NewReader(string(body)))
			if err != nil {
				log.Printf("[webhook] error calling %s: %v", url, err)
				return
			}
			resp.Body.Close()
			log.Printf("[webhook] called %s (status %d)", url, resp.StatusCode)
		}(u)
	}
}

// validateCurrentLimitsConsistent checks that for every limit type with a global limit,
// the sum of per-container limits does not exceed the global limit.
func (s *Server) validateCurrentLimitsConsistent() error {
	globalLimits, err := s.store.GetAllScopeLimits(model.ScopeHost)
	if err != nil {
		return fmt.Errorf("failed to read global limits: %w", err)
	}
	accum, _ := s.store.GetScopeUsageAccum(model.ScopeHost)
	for lt, globalLimit := range globalLimits {
		if globalLimit == 0 {
			continue
		}
		sum := s.sumContainerLimits(lt, "")
		if accum != nil {
			sum += accum[lt]
		}
		if sum > globalLimit {
			return fmt.Errorf("sum of per-container %s limits + accumulated usage from removed containers (%d) exceeds global limit (%d)", lt, sum, globalLimit)
		}
	}
	return nil
}

// applyInferenceSetting applies one runtime setting ("models", "queue_size",
// "timeout") to a provider's queue.
func (s *Server) applyInferenceSetting(name, setting string, val interface{}) error {
	q := s.inferenceQueue(name)
	if q == nil {
		return fmt.Errorf("%s not configured", name)
	}
	switch setting {
	case "models":
		arr, ok := val.([]interface{})
		if !ok {
			return fmt.Errorf("expected array of strings")
		}
		models := make([]string, 0, len(arr))
		for _, v := range arr {
			m, ok := v.(string)
			if !ok {
				return fmt.Errorf("expected array of strings")
			}
			models = append(models, m)
		}
		q.SetAllowedModels(models)
	case "queue_size":
		n, ok := val.(float64)
		if !ok {
			return fmt.Errorf("expected number")
		}
		q.SetMaxQueueSize(int(n))
	case "timeout":
		str, ok := val.(string)
		if !ok {
			return fmt.Errorf("expected duration string")
		}
		d, err := time.ParseDuration(str)
		if err != nil {
			return err
		}
		q.SetRequestTimeout(d)
	default:
		return fmt.Errorf("unknown setting")
	}
	return nil
}

// initInference lazily creates a provider's queue ("ollama" or "lmstudio")
// when its URL is set at runtime and the queue wasn't created at startup.
func (s *Server) initInference(name, serverURL string, st *proxy.SpendingTracker) {
	provider := ollama.ProviderOllama
	if name == "lmstudio" {
		provider = ollama.ProviderLMStudio
	}
	cfg := ollama.Config{
		Provider:       provider,
		OllamaURL:      serverURL,
		MaxQueueSize:   50,
		RequestTimeout: 120 * time.Second,
		Bids:           s.bids,
		Scheduler:      s.scheduler(),
	}
	q := ollama.NewQueue(cfg, s.proxy, s.store, s.bus)
	q.SetActivityRecorder(func(containerID string, act proxy.ProxyActivity) {
		st.RecordActivity(containerID, act)
	})
	if name == "lmstudio" {
		s.lmstudio = q
		st.SetLMStudioHandler(q)
	} else {
		s.ollama = q
		st.SetOllamaHandler(q)
	}
	st.EnableHost(name, true)

	// Restore persisted bids for existing containers
	if containers, err := s.store.ListContainers(); err == nil {
		ids := make([]string, len(containers))
		for i, c := range containers {
			ids[i] = c.ID
		}
		q.RestoreBids(ids)
	}
	log.Printf("[api] %s proxy lazily initialized: %s", provider.Label, serverURL)
}

// sumContainerLimits returns the sum of per-container limits for the given limit type,
// optionally excluding one container.
func (s *Server) sumContainerLimits(lt model.LimitType, excludeID string) int64 {
	containers, err := s.store.ListContainers()
	if err != nil {
		return 0
	}
	var sum int64
	for _, c := range containers {
		if c.ID == excludeID {
			continue
		}
		lim, _ := s.store.GetLimit(c.ID, lt)
		sum += lim
	}
	return sum
}

// getContainerState returns the Docker state string for a container.
func (s *Server) getContainerState(dockerID string) string {
	ctx := context.Background()
	info, err := s.docker.InspectContainer(ctx, dockerID)
	if err != nil {
		return "deleted"
	}
	switch {
	case info.State.Paused:
		return "paused"
	case info.State.Running:
		return "running"
	default:
		return "exited"
	}
}

// --- Segments ---

func (s *Server) handleSegments(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		segments, err := s.store.ListSegments()
		if err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		if segments == nil {
			segments = []model.Segment{}
		}
		writeJSON(w, map[string]interface{}{"segments": segments})

	case http.MethodPost:
		var req struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		}
		dec := json.NewDecoder(r.Body)
		dec.DisallowUnknownFields()
		if err := dec.Decode(&req); err != nil {
			writeError(w, http.StatusBadRequest, fmt.Errorf("invalid request: %w", err))
			return
		}
		if req.ID == "" {
			writeError(w, http.StatusBadRequest, fmt.Errorf("id is required"))
			return
		}
		if req.Name == "" {
			req.Name = req.ID
		}
		seg, err := s.store.CreateSegment(req.ID, req.Name)
		if err != nil {
			writeError(w, http.StatusConflict, err)
			return
		}
		if s.bus != nil {
			s.bus.PublishData(events.SegmentCreate, "", events.SegmentEventData{
				SegmentID: seg.ID, Name: seg.Name,
			})
		}
		w.WriteHeader(http.StatusCreated)
		writeJSON(w, seg)

	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (s *Server) handleSegmentRoutes(w http.ResponseWriter, r *http.Request) {
	// Parse /segments/{id}[/sub[/sub2]]
	path := strings.TrimPrefix(r.URL.Path, "/segments/")
	parts := strings.SplitN(path, "/", 3)
	segID := parts[0]
	if segID == "" {
		writeError(w, http.StatusBadRequest, fmt.Errorf("segment id required"))
		return
	}

	sub := ""
	sub2 := ""
	if len(parts) > 1 {
		sub = parts[1]
	}
	if len(parts) > 2 {
		sub2 = parts[2]
	}

	switch sub {
	case "":
		s.handleSegmentDetail(w, r, segID)
	case "limits":
		s.handleSegmentLimits(w, r, segID)
	case "usage":
		s.handleSegmentUsage(w, r, segID)
	case "containers":
		if sub2 == "" {
			s.handleSegmentContainers(w, r, segID)
		} else {
			// /segments/{id}/containers/{cid}[/sub]
			cParts := strings.SplitN(sub2, "/", 2)
			cid := cParts[0]
			action := ""
			if len(cParts) > 1 {
				action = cParts[1]
			}

			// Resolve and validate container is in this segment
			containerID, err := s.store.ResolveContainerID(cid)
			if err != nil {
				writeError(w, http.StatusNotFound, err)
				return
			}

			switch action {
			case "assign":
				s.handleSegmentAssign(w, r, segID, containerID)
				return
			case "unassign":
				s.handleSegmentUnassign(w, r, segID, containerID)
				return
			}

			// For all other sub-actions, container must belong to this segment
			c, err := s.store.GetContainer(containerID)
			if err != nil {
				writeError(w, http.StatusNotFound, err)
				return
			}
			if c.SegmentID != segID {
				writeError(w, http.StatusForbidden, fmt.Errorf("container %s is not in segment %q", containerID, segID))
				return
			}

			// Dispatch to main handlers with resolved container ID
			switch action {
			case "":
				s.handleContainerInfo(w, r, containerID)
			case "limits":
				s.handleLimits(w, r, containerID)
			case "usage":
				s.handleUsage(w, r, containerID)
			case "clone":
				s.handleClone(w, r, containerID)
			case "activity":
				s.handleActivity(w, r, containerID)
			case "freeze":
				s.handleFreeze(w, r, containerID)
			case "unfreeze":
				s.handleUnfreeze(w, r, containerID)
			case "ollama/bid", "lmstudio/bid", "inference/bid":
				s.handleInferenceBidForContainer(w, r, strings.TrimSuffix(action, "/bid"), containerID)
			case "ollama/queue", "lmstudio/queue", "inference/queue":
				s.handleInferenceCancelForContainer(w, r, strings.TrimSuffix(action, "/queue"), containerID)
			default:
				http.NotFound(w, r)
			}
		}
	case "freeze-all":
		s.handleSegmentFreezeAll(w, r, segID)
	case "unfreeze-all":
		s.handleSegmentUnfreezeAll(w, r, segID)
	case "config":
		s.handleSegmentConfig(w, r, segID)
	case "events":
		// Scoped events stream — delegate to main handler (client filters)
		s.handleEvents(w, r)
	default:
		http.NotFound(w, r)
	}
}

func (s *Server) handleSegmentDetail(w http.ResponseWriter, r *http.Request, segID string) {
	switch r.Method {
	case http.MethodGet:
		seg, err := s.store.GetSegment(segID)
		if err != nil {
			writeError(w, http.StatusNotFound, err)
			return
		}
		scope := model.SegmentScope(segID)
		limits, _ := s.store.GetAllScopeLimits(scope)
		containers, _ := s.store.ListContainersByScope(scope)

		// Aggregate usage
		usage := make(map[model.LimitType]int64)
		for _, c := range containers {
			if u, err := s.store.GetAllUsage(c.ID); err == nil {
				for lt, v := range u {
					usage[lt] += v
				}
			}
		}
		if accum, err := s.store.GetScopeUsageAccum(scope); err == nil {
			for lt, v := range accum {
				usage[lt] += v
			}
		}

		enforced := s.enforcement.GetScopeEnforced(scope)

		writeJSON(w, map[string]interface{}{
			"segment":    seg,
			"limits":     limits,
			"usage":      usage,
			"enforced":   enforced,
			"containers": len(containers),
		})

	case http.MethodDelete:
		if err := s.store.DeleteSegment(segID); err != nil {
			writeError(w, http.StatusConflict, err)
			return
		}
		if s.bus != nil {
			s.bus.PublishData(events.SegmentDelete, "", events.SegmentEventData{
				SegmentID: segID,
			})
		}
		writeJSON(w, map[string]interface{}{"deleted": segID})

	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (s *Server) handleSegmentLimits(w http.ResponseWriter, r *http.Request, segID string) {
	scope := model.SegmentScope(segID)

	switch r.Method {
	case http.MethodGet:
		limits, err := s.store.GetAllScopeLimits(scope)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		writeJSON(w, limits)

	case http.MethodPut:
		// Verify segment exists
		if _, err := s.store.GetSegment(segID); err != nil {
			writeError(w, http.StatusNotFound, err)
			return
		}

		var req struct {
			Type      string `json:"type"`
			Value     int64  `json:"value"`
			Operation string `json:"operation"`
		}
		dec := json.NewDecoder(r.Body)
		dec.DisallowUnknownFields()
		if err := dec.Decode(&req); err != nil {
			writeError(w, http.StatusBadRequest, fmt.Errorf("invalid request: %w", err))
			return
		}

		lt := model.LimitType(req.Type)
		op := req.Operation
		if op == "" {
			op = "set"
		}

		oldValue, _ := s.store.GetScopeLimit(scope, lt)

		var newValue int64
		switch op {
		case "set":
			newValue = req.Value
		case "increase":
			newValue = oldValue + req.Value
		case "decrease":
			newValue = oldValue - req.Value
			if newValue < 0 {
				newValue = 0
			}
		default:
			writeError(w, http.StatusBadRequest, fmt.Errorf("invalid operation: %s", op))
			return
		}

		if err := s.store.SetScopeLimit(scope, lt, newValue); err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}

		if s.bus != nil {
			s.bus.PublishData(events.LimitChange, "", events.LimitChangeData{
				LimitType: req.Type,
				OldValue:  oldValue,
				NewValue:  newValue,
				Operation: op,
			})
		}

		writeJSON(w, map[string]interface{}{
			"type":      req.Type,
			"value":     newValue,
			"old_value": oldValue,
			"operation": op,
			"applied":   "full",
			"scope":     "segment:" + segID,
		})

	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (s *Server) handleSegmentUsage(w http.ResponseWriter, r *http.Request, segID string) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	scope := model.SegmentScope(segID)
	containers, err := s.store.ListContainersByScope(scope)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}

	usage := make(map[model.LimitType]int64)
	for _, c := range containers {
		if u, err := s.store.GetAllUsage(c.ID); err == nil {
			for lt, v := range u {
				usage[lt] += v
			}
		}
	}
	if accum, err := s.store.GetScopeUsageAccum(scope); err == nil {
		for lt, v := range accum {
			usage[lt] += v
		}
	}

	limits, _ := s.store.GetAllScopeLimits(scope)
	enforced := s.enforcement.GetScopeEnforced(scope)

	writeJSON(w, map[string]interface{}{
		"usage":    usage,
		"limits":   limits,
		"enforced": enforced,
	})
}

func (s *Server) handleSegmentContainers(w http.ResponseWriter, r *http.Request, segID string) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	scope := model.SegmentScope(segID)
	containers, err := s.store.ListContainersByScope(scope)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}

	// Aggregate segment usage
	segUsage := make(map[model.LimitType]int64)
	var statuses []map[string]interface{}
	for _, c := range containers {
		limits, _ := s.store.GetAllLimits(c.ID)
		usage, _ := s.store.GetAllUsage(c.ID)
		enforced := s.enforcement.GetEnforced(c.ID)
		state := s.getContainerState(c.DockerID)

		for lt, v := range usage {
			segUsage[lt] += v
		}

		statuses = append(statuses, map[string]interface{}{
			"container": c,
			"limits":    limits,
			"usage":     usage,
			"enforced":  enforced,
			"state":     state,
			"frozen":    s.enforcement.IsFrozen(c.ID),
		})
	}
	if accum, err := s.store.GetScopeUsageAccum(scope); err == nil {
		for lt, v := range accum {
			segUsage[lt] += v
		}
	}

	segLimits, _ := s.store.GetAllScopeLimits(scope)
	segEnforced := s.enforcement.GetScopeEnforced(scope)

	// Response structure mirrors /containers so dashboard works with either endpoint.
	// host_* fields are populated with segment data when scoped (dashboard's top panel
	// then shows segment limits).
	writeJSON(w, map[string]interface{}{
		"containers":      statuses,
		"host_limits":     segLimits,
		"host_usage":      segUsage,
		"host_enforced":   segEnforced,
		"global_limits":   segLimits,
		"global_usage":    segUsage,
		"global_enforced": segEnforced,
		"scope":           string(scope),
	})
}

func (s *Server) handleSegmentAssign(w http.ResponseWriter, r *http.Request, segID, containerID string) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	// Verify segment exists
	if _, err := s.store.GetSegment(segID); err != nil {
		writeError(w, http.StatusNotFound, fmt.Errorf("segment %q not found", segID))
		return
	}

	// Verify container exists
	c, err := s.store.GetContainer(containerID)
	if err != nil {
		writeError(w, http.StatusNotFound, err)
		return
	}

	// Check if already in another segment
	if c.SegmentID != "" && c.SegmentID != segID {
		writeError(w, http.StatusConflict, fmt.Errorf("container %s already in segment %q; unassign first", containerID, c.SegmentID))
		return
	}

	if err := s.store.SetContainerSegment(containerID, &segID); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}

	// Update proxy scope tracking
	if st, ok := s.proxy.(*proxy.SpendingTracker); ok {
		st.SetContainerScope(containerID, model.SegmentScope(segID))
	}

	if s.bus != nil {
		s.bus.PublishData(events.ContainerAssign, containerID, events.ContainerAssignData{
			SegmentID: segID,
		})
	}

	writeJSON(w, map[string]interface{}{"assigned": segID, "container": containerID})
}

func (s *Server) handleSegmentUnassign(w http.ResponseWriter, r *http.Request, segID, containerID string) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	c, err := s.store.GetContainer(containerID)
	if err != nil {
		writeError(w, http.StatusNotFound, err)
		return
	}

	if c.SegmentID != segID {
		writeError(w, http.StatusConflict, fmt.Errorf("container %s is not in segment %q", containerID, segID))
		return
	}

	if err := s.store.SetContainerSegment(containerID, nil); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}

	// Update proxy scope tracking
	if st, ok := s.proxy.(*proxy.SpendingTracker); ok {
		st.SetContainerScope(containerID, model.ScopeHost)
	}

	if s.bus != nil {
		s.bus.PublishData(events.ContainerUnassign, containerID, events.ContainerAssignData{
			SegmentID: segID,
		})
	}

	writeJSON(w, map[string]interface{}{"unassigned": segID, "container": containerID})
}

func (s *Server) handleSegmentFreezeAll(w http.ResponseWriter, r *http.Request, segID string) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	scope := model.SegmentScope(segID)
	containers, err := s.store.ListContainersByScope(scope)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}

	var frozen []string
	for _, c := range containers {
		if err := s.enforcement.Freeze(c.ID); err == nil {
			frozen = append(frozen, c.ID)
			s.cancelInferencePending(c.ID)
		}
	}
	writeJSON(w, map[string]interface{}{"frozen": frozen, "count": len(frozen)})
}

func (s *Server) handleSegmentUnfreezeAll(w http.ResponseWriter, r *http.Request, segID string) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	scope := model.SegmentScope(segID)
	containers, err := s.store.ListContainersByScope(scope)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}

	var unfrozen []string
	for _, c := range containers {
		if _, err := s.enforcement.Unfreeze(c.ID); err == nil {
			unfrozen = append(unfrozen, c.ID)
		}
	}
	writeJSON(w, map[string]interface{}{"unfrozen": unfrozen, "count": len(unfrozen)})
}

func (s *Server) handleSegmentConfig(w http.ResponseWriter, r *http.Request, segID string) {
	if _, err := s.store.GetSegment(segID); err != nil {
		writeError(w, http.StatusNotFound, err)
		return
	}

	switch r.Method {
	case http.MethodGet:
		// Return effective config: segment overrides merged with host defaults
		segCfg, err := s.store.GetAllSegmentConfig(segID)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}

		// Build effective config starting from host config, overlaying segment overrides
		effective := s.buildConfigResponse()
		for k, v := range segCfg {
			effective[k] = v
		}
		effective["_segment_overrides"] = segCfg
		writeJSON(w, effective)

	case http.MethodPut:
		var req map[string]interface{}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeError(w, http.StatusBadRequest, fmt.Errorf("invalid JSON: %w", err))
			return
		}

		for key, val := range req {
			strVal := fmt.Sprintf("%v", val)
			if err := s.store.SetSegmentConfig(segID, key, strVal); err != nil {
				writeError(w, http.StatusInternalServerError, err)
				return
			}
		}

		writeJSON(w, map[string]interface{}{"updated": len(req), "segment": segID})

	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// --- Scoped Listeners ---

// ScopedHandler returns an HTTP handler that filters all requests through a scope.
// For segment scopes: only segment containers visible, segment limits/usage, no host limit modification.
func (s *Server) ScopedHandler(scope model.Scope) http.Handler {
	mux := http.NewServeMux()

	// Scoped container list
	mux.HandleFunc("/containers", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		containers, err := s.store.ListContainersByScope(scope)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		var statuses []map[string]interface{}
		for _, c := range containers {
			limits, _ := s.store.GetAllLimits(c.ID)
			usage, _ := s.store.GetAllUsage(c.ID)
			enforced := s.enforcement.GetEnforced(c.ID)
			state := s.getContainerState(c.DockerID)
			statuses = append(statuses, map[string]interface{}{
				"container": c,
				"limits":    limits,
				"usage":     usage,
				"enforced":  enforced,
				"state":     state,
				"frozen":    s.enforcement.IsFrozen(c.ID),
			})
		}

		scopeLimits, _ := s.store.GetAllScopeLimits(scope)
		scopeEnforced := s.enforcement.GetScopeEnforced(scope)

		// Aggregate usage
		scopeUsage := make(map[model.LimitType]int64)
		for _, c := range containers {
			if u, err := s.store.GetAllUsage(c.ID); err == nil {
				for lt, v := range u {
					scopeUsage[lt] += v
				}
			}
		}
		if accum, err := s.store.GetScopeUsageAccum(scope); err == nil {
			for lt, v := range accum {
				scopeUsage[lt] += v
			}
		}

		writeJSON(w, map[string]interface{}{
			"containers":     statuses,
			"scope":          string(scope),
			"scope_limits":   scopeLimits,
			"scope_usage":    scopeUsage,
			"scope_enforced": scopeEnforced,
		})
	})

	// Scoped container detail (delegate to main handler, it resolves by ID)
	mux.HandleFunc("/containers/", s.handleContainer)

	// Scoped limits
	mux.HandleFunc("/limits", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			limits, _ := s.store.GetAllScopeLimits(scope)
			writeJSON(w, limits)
		case http.MethodPut:
			if scope.IsSegment() {
				s.handleSegmentLimits(w, r, scope.SegmentID())
			} else {
				s.handleGlobalLimits(w, r)
			}
		default:
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		}
	})

	// Scoped usage
	mux.HandleFunc("/usage", func(w http.ResponseWriter, r *http.Request) {
		if scope.IsSegment() {
			s.handleSegmentUsage(w, r, scope.SegmentID())
		} else {
			s.handleSelfUsage(w, r)
		}
	})

	// /global-limits points to scope limits on scoped listeners (backward compat)
	// /host-limits is NOT available on scoped listeners — use /limits or /global-limits
	scopeLimitsHandler := func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			limits, _ := s.store.GetAllScopeLimits(scope)
			writeJSON(w, limits)
		case http.MethodPut:
			if scope.IsSegment() {
				s.handleSegmentLimits(w, r, scope.SegmentID())
			} else {
				s.handleGlobalLimits(w, r)
			}
		default:
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		}
	}
	mux.HandleFunc("/global-limits", scopeLimitsHandler)

	// Events (unscoped — events carry container_id, client can filter)
	mux.HandleFunc("/events", s.handleEvents)

	return mux
}

func (s *Server) handleScopedListeners(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		s.scopedMu.Lock()
		result := make([]map[string]interface{}, 0, len(s.scopedListeners))
		for _, sl := range s.scopedListeners {
			result = append(result, map[string]interface{}{
				"id":     sl.ID,
				"scope":  string(sl.Scope),
				"listen": sl.Listen,
				"socket": sl.Socket,
			})
		}
		s.scopedMu.Unlock()
		writeJSON(w, map[string]interface{}{"listeners": result})

	case http.MethodPost:
		var req struct {
			Scope  string `json:"scope"`
			Listen string `json:"listen"`
			Socket string `json:"socket"`
		}
		dec := json.NewDecoder(r.Body)
		dec.DisallowUnknownFields()
		if err := dec.Decode(&req); err != nil {
			writeError(w, http.StatusBadRequest, fmt.Errorf("invalid request: %w", err))
			return
		}
		if req.Listen == "" && req.Socket == "" {
			writeError(w, http.StatusBadRequest, fmt.Errorf("listen or socket required"))
			return
		}

		scope := model.Scope(req.Scope)
		if scope.IsSegment() {
			if _, err := s.store.GetSegment(scope.SegmentID()); err != nil {
				writeError(w, http.StatusNotFound, fmt.Errorf("segment %q not found", scope.SegmentID()))
				return
			}
		}

		id := fmt.Sprintf("sl-%d", time.Now().UnixNano())
		handler := s.ScopedHandler(scope)

		var ln net.Listener
		var err error
		addr := req.Listen
		if req.Socket != "" {
			os.Remove(req.Socket) // clean up stale socket
			ln, err = net.Listen("unix", req.Socket)
			addr = req.Socket
		} else {
			ln, err = net.Listen("tcp", req.Listen)
			addr = ln.Addr().String()
		}
		if err != nil {
			writeError(w, http.StatusInternalServerError, fmt.Errorf("listen: %w", err))
			return
		}

		srv := &http.Server{Handler: handler}
		go srv.Serve(ln)

		sl := &scopedListener{
			ID:     id,
			Scope:  scope,
			Listen: addr,
			Socket: req.Socket,
			server: srv,
			ln:     ln,
		}

		s.scopedMu.Lock()
		s.scopedListeners[id] = sl
		s.scopedMu.Unlock()

		log.Printf("[api] scoped listener %s started on %s (scope=%s)", id, addr, scope)

		w.WriteHeader(http.StatusCreated)
		writeJSON(w, map[string]interface{}{
			"id":     id,
			"scope":  string(scope),
			"listen": addr,
			"socket": req.Socket,
		})

	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (s *Server) handleScopedListenerByID(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimPrefix(r.URL.Path, "/scoped-listeners/")
	if id == "" {
		http.NotFound(w, r)
		return
	}

	if r.Method != http.MethodDelete {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	s.scopedMu.Lock()
	sl, ok := s.scopedListeners[id]
	if ok {
		delete(s.scopedListeners, id)
	}
	s.scopedMu.Unlock()

	if !ok {
		writeError(w, http.StatusNotFound, fmt.Errorf("listener %q not found", id))
		return
	}

	sl.server.Close()
	log.Printf("[api] scoped listener %s stopped", id)
	writeJSON(w, map[string]interface{}{"deleted": id})
}

// --- Freeze/Unfreeze ---

func (s *Server) handleFreeze(w http.ResponseWriter, r *http.Request, containerID string) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if err := s.enforcement.Freeze(containerID); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	s.cancelInferencePending(containerID)
	writeJSON(w, map[string]string{"status": "frozen"})
}

func (s *Server) handleUnfreeze(w http.ResponseWriter, r *http.Request, containerID string) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	enforcementActive, err := s.enforcement.Unfreeze(containerID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, map[string]interface{}{
		"status":             "unfrozen",
		"enforcement_active": enforcementActive,
	})
}

func (s *Server) handleFreezeAll(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	containers, err := s.store.ListContainers()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	var results []map[string]interface{}
	for _, c := range containers {
		err := s.enforcement.Freeze(c.ID)
		entry := map[string]interface{}{
			"id":     c.ID,
			"name":   c.Name,
			"status": "frozen",
		}
		if err != nil {
			entry["status"] = "error"
			entry["error"] = err.Error()
		} else {
			s.cancelInferencePending(c.ID)
		}
		results = append(results, entry)
	}
	writeJSON(w, map[string]interface{}{"results": results})
}

func (s *Server) handleUnfreezeAll(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	containers, err := s.store.ListContainers()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	var results []map[string]interface{}
	for _, c := range containers {
		enforcementActive, err := s.enforcement.Unfreeze(c.ID)
		entry := map[string]interface{}{
			"id":                 c.ID,
			"name":               c.Name,
			"status":             "unfrozen",
			"enforcement_active": enforcementActive,
		}
		if err != nil {
			entry["status"] = "error"
			entry["error"] = err.Error()
		}
		results = append(results, entry)
	}
	writeJSON(w, map[string]interface{}{"results": results})
}

// --- API Documentation ---

func (s *Server) handleDocs(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	type endpoint struct {
		Method      string      `json:"method"`
		Path        string      `json:"path"`
		Description string      `json:"description"`
		Request     interface{} `json:"request,omitempty"`
	}
	type section struct {
		Title       string     `json:"title"`
		Description string     `json:"description,omitempty"`
		Endpoints   []endpoint `json:"endpoints"`
	}

	docs := map[string]interface{}{
		"title":   "Docker Dynamic Limits API",
		"version": "1.0",
		"sections": []section{
			{
				Title: "Containers",
				Endpoints: []endpoint{
					{Method: "GET", Path: "/containers", Description: "List all containers with status, limits, usage, and global/host aggregates"},
					{Method: "GET", Path: "/containers/{id}", Description: "Get container detail including limits, usage, enforced state, proxy activity"},
					{Method: "DELETE", Path: "/containers/{id}", Description: "Remove a container from tracking"},
					{Method: "GET", Path: "/containers/{id}/limits", Description: "Get all limits for a container"},
					{Method: "PUT", Path: "/containers/{id}/limits", Description: "Set, increase, or decrease a limit for a container",
						Request: map[string]string{"type": "string (limit type)", "value": "int64", "operation": "string (set|increase|decrease, default: set)"}},
					{Method: "GET", Path: "/containers/{id}/usage", Description: "Get all usage for a container"},
					{Method: "POST", Path: "/containers/{id}/clone", Description: "Clone a container with its limits",
						Request: map[string]string{"name": "string (optional new name)"}},
					{Method: "GET", Path: "/containers/{id}/activity", Description: "Get recent proxy activity for a container"},
					{Method: "POST", Path: "/containers/{id}/freeze", Description: "Freeze a container (pause + suspend byte-second accumulators)"},
					{Method: "POST", Path: "/containers/{id}/unfreeze", Description: "Unfreeze a container"},
				},
			},
			{
				Title: "Registration",
				Endpoints: []endpoint{
					{Method: "POST", Path: "/register", Description: "Register a Docker container for tracking",
						Request: map[string]string{"container_id": "string (required)", "segment_id": "string (optional)"}},
				},
			},
			{
				Title:       "Host Limits",
				Description: "Global/host-level shared budget limits. Sum of all container usage is checked against these limits.",
				Endpoints: []endpoint{
					{Method: "GET", Path: "/host-limits", Description: "Get all host-level limits"},
					{Method: "PUT", Path: "/host-limits", Description: "Set, increase, or decrease a host-level limit",
						Request: map[string]string{"type": "string (limit type)", "value": "int64", "operation": "string (set|increase|decrease, default: set)"}},
					{Method: "GET", Path: "/global-limits", Description: "Alias for GET /host-limits"},
					{Method: "PUT", Path: "/global-limits", Description: "Alias for PUT /host-limits"},
				},
			},
			{
				Title:       "Segments",
				Description: "Segment management for grouping containers with shared limits and config",
				Endpoints: []endpoint{
					{Method: "GET", Path: "/segments", Description: "List all segments"},
					{Method: "POST", Path: "/segments", Description: "Create a new segment",
						Request: map[string]string{"id": "string (required)", "name": "string (optional, defaults to id)"}},
					{Method: "GET", Path: "/segments/{id}", Description: "Get segment detail with limits, usage, enforced state, container count"},
					{Method: "DELETE", Path: "/segments/{id}", Description: "Delete a segment (fails if containers are still assigned)"},
					{Method: "GET", Path: "/segments/{id}/limits", Description: "Get all limits for a segment"},
					{Method: "PUT", Path: "/segments/{id}/limits", Description: "Set, increase, or decrease a segment limit",
						Request: map[string]string{"type": "string (limit type)", "value": "int64", "operation": "string (set|increase|decrease, default: set)"}},
					{Method: "GET", Path: "/segments/{id}/usage", Description: "Get aggregated usage across all containers in the segment"},
					{Method: "GET", Path: "/segments/{id}/containers", Description: "List containers in a segment with limits, usage, and segment aggregates"},
					{Method: "POST", Path: "/segments/{id}/containers/{cid}/assign", Description: "Assign a container to this segment"},
					{Method: "POST", Path: "/segments/{id}/containers/{cid}/unassign", Description: "Unassign a container from this segment"},
					{Method: "GET", Path: "/segments/{id}/containers/{cid}", Description: "Get container detail (container must belong to segment)"},
					{Method: "GET", Path: "/segments/{id}/containers/{cid}/limits", Description: "Get container limits (container must belong to segment)"},
					{Method: "PUT", Path: "/segments/{id}/containers/{cid}/limits", Description: "Set container limits (container must belong to segment)"},
					{Method: "GET", Path: "/segments/{id}/containers/{cid}/usage", Description: "Get container usage (container must belong to segment)"},
					{Method: "POST", Path: "/segments/{id}/containers/{cid}/clone", Description: "Clone container (container must belong to segment)"},
					{Method: "GET", Path: "/segments/{id}/containers/{cid}/activity", Description: "Get container proxy activity (container must belong to segment)"},
					{Method: "POST", Path: "/segments/{id}/containers/{cid}/freeze", Description: "Freeze container (container must belong to segment)"},
					{Method: "POST", Path: "/segments/{id}/containers/{cid}/unfreeze", Description: "Unfreeze container (container must belong to segment)"},
					{Method: "POST", Path: "/segments/{id}/freeze-all", Description: "Freeze all containers in this segment"},
					{Method: "POST", Path: "/segments/{id}/unfreeze-all", Description: "Unfreeze all containers in this segment"},
					{Method: "GET", Path: "/segments/{id}/config", Description: "Get effective config for a segment (host defaults + segment overrides)"},
					{Method: "PUT", Path: "/segments/{id}/config", Description: "Set segment config overrides"},
				},
			},
			{
				Title:       "Scoped Listeners",
				Description: "Create additional HTTP listeners scoped to a segment or host, providing filtered views",
				Endpoints: []endpoint{
					{Method: "GET", Path: "/scoped-listeners", Description: "List all active scoped listeners"},
					{Method: "POST", Path: "/scoped-listeners", Description: "Create a new scoped listener",
						Request: map[string]string{"scope": "string (e.g. 'host' or 'segment:myid')", "listen": "string (TCP address, e.g. ':9090')", "socket": "string (Unix socket path, alternative to listen)"}},
					{Method: "DELETE", Path: "/scoped-listeners/{id}", Description: "Stop and remove a scoped listener"},
				},
			},
			{
				Title:       "Configuration",
				Description: "Runtime daemon configuration. Changes are persisted to config.json.",
				Endpoints: []endpoint{
					{Method: "GET", Path: "/config", Description: "Get current configuration (API keys are masked)"},
					{Method: "PUT", Path: "/config", Description: "Update configuration (partial updates supported)"},
				},
			},
			{
				Title: "Events",
				Endpoints: []endpoint{
					{Method: "GET", Path: "/events", Description: "WebSocket endpoint for real-time event streaming"},
				},
			},
			{
				Title: "Freeze / Unfreeze",
				Endpoints: []endpoint{
					{Method: "POST", Path: "/freeze-all", Description: "Freeze all containers"},
					{Method: "POST", Path: "/unfreeze-all", Description: "Unfreeze all containers"},
				},
			},
			{
				Title:       "Self-Query",
				Description: "Container self-query endpoints. Container identifies itself via source IP or query parameter.",
				Endpoints: []endpoint{
					{Method: "GET", Path: "/usage", Description: "Get own usage and limits (identified by IP, ?id=, or X-Container-ID header)"},
					{Method: "GET", Path: "/limits", Description: "Get own limits (identified by IP, ?id=, or X-Container-ID header)"},
				},
			},
			{
				Title:       "Ollama",
				Description: "Ollama queue management for shared GPU inference",
				Endpoints: []endpoint{
					{Method: "GET", Path: "/ollama/queue", Description: "Get the shared inference queue status (same as /inference/queue)"},
					{Method: "DELETE", Path: "/ollama/queue", Description: "Cancel own pending Ollama request (container identified by source IP)"},
					{Method: "GET", Path: "/ollama/models", Description: "Get list of allowed Ollama models"},
					{Method: "GET", Path: "/ollama/bid", Description: "Get own shared inference bid (container identified by source IP)"},
					{Method: "PUT", Path: "/ollama/bid", Description: "Set own shared inference bid (container identified by source IP)"},
					{Method: "GET", Path: "/containers/{id}/ollama/bid", Description: "Get a container's shared inference bid"},
					{Method: "PUT", Path: "/containers/{id}/ollama/bid", Description: "Set a container's shared inference bid"},
					{Method: "DELETE", Path: "/containers/{id}/ollama/queue", Description: "Cancel pending Ollama request for a container"},
				},
			},
			{
				Title:       "LM Studio",
				Description: "LM Studio (incl. LM Link) bid queue; containers send Anthropic /v1/messages or OpenAI /v1/chat/completions requests through the proxy to the configured lmstudio-url",
				Endpoints: []endpoint{
					{Method: "GET", Path: "/lmstudio/queue", Description: "Get the shared inference queue status (same as /inference/queue)"},
					{Method: "DELETE", Path: "/lmstudio/queue", Description: "Cancel own pending LM Studio request (container identified by source IP)"},
					{Method: "GET", Path: "/lmstudio/models", Description: "Get list of allowed LM Studio models"},
					{Method: "GET", Path: "/lmstudio/bid", Description: "Get own shared inference bid (container identified by source IP)"},
					{Method: "PUT", Path: "/lmstudio/bid", Description: "Set own shared inference bid (container identified by source IP)"},
					{Method: "GET", Path: "/containers/{id}/lmstudio/bid", Description: "Get a container's shared inference bid"},
					{Method: "PUT", Path: "/containers/{id}/lmstudio/bid", Description: "Set a container's shared inference bid"},
					{Method: "DELETE", Path: "/containers/{id}/lmstudio/queue", Description: "Cancel pending LM Studio request for a container"},
				},
			},
			{
				Title:       "Inference queue and bid",
				Description: "Ollama and LM Studio share one bid queue (one GPU): one request runs at a time, highest bid first, FIFO for equal bids, and a container may have only one pending or active request across both providers (409 otherwise). One standing bid per container (milli-cents per wall-second); /ollama/bid and /lmstudio/bid read and write the same value",
				Endpoints: []endpoint{
					{Method: "GET", Path: "/inference/queue", Description: "Get the shared queue: active and pending requests, each with its provider"},
					{Method: "DELETE", Path: "/inference/queue", Description: "Cancel own pending request, whichever provider (container identified by source IP)"},
					{Method: "DELETE", Path: "/containers/{id}/inference/queue", Description: "Cancel a container's pending request, whichever provider"},
					{Method: "GET", Path: "/inference/bid", Description: "Get own bid (container identified by source IP)"},
					{Method: "PUT", Path: "/inference/bid", Description: "Set own bid (container identified by source IP)"},
					{Method: "GET", Path: "/containers/{id}/inference/bid", Description: "Get a container's bid"},
					{Method: "PUT", Path: "/containers/{id}/inference/bid", Description: "Set a container's bid"},
				},
			},
			{
				Title: "Providers",
				Endpoints: []endpoint{
					{Method: "GET", Path: "/providers", Description: "Get provider enabled states and Ollama/LM Studio availability"},
					{Method: "PUT", Path: "/providers", Description: "Enable or disable provider hosts"},
				},
			},
		},
	}

	writeJSON(w, docs)
}

func writeJSON(w http.ResponseWriter, v interface{}) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, code int, err error) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
}

func writeJSON400(w http.ResponseWriter, v interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusBadRequest)
	json.NewEncoder(w).Encode(v)
}

// validateJSONKeys returns an error if the map contains keys not in the allowed set.
func validateJSONKeys(data map[string]interface{}, allowed ...string) error {
	allowedSet := make(map[string]bool, len(allowed))
	for _, k := range allowed {
		allowedSet[k] = true
	}
	for k := range data {
		if !allowedSet[k] {
			return fmt.Errorf("unrecognized parameter: %q", k)
		}
	}
	return nil
}
