// SPDX-FileCopyrightText: 2025 Contributors to the IronCore project
// SPDX-License-Identifier: Apache-2.0

package server

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/go-logr/logr"
)

var (
	//go:embed data/**
	dataFS embed.FS
)

type Collection struct {
	Members []Member `json:"Members"`
}

type Member struct {
	OdataID string `json:"@odata.id"`
}

const (
	PowerOffState = "Off"
	PowerOnState  = "On"
)

// Power state categories for system reset actions.
var (
	powerOffStates   = []string{"ForceOff", "GracefulShutdown", "PushPowerButton"}
	powerOnStates    = []string{"On", "ForceOn"}
	powerResetStates = []string{"GracefulRestart", "ForceRestart", "Nmi", "PowerCycle"}
)

// Power state categories for BMC reset actions.
var powerResetBMCStates = []string{"GracefulRestart", "ForceRestart"}

var (
	errNotFound    = errors.New("resource not found")
	errCorruptJSON = errors.New("corrupt embedded JSON")
	errLocked      = errors.New("resource locked")
	errBadReset    = errors.New("unknown reset type")
)

// Option is a functional option for configuring a MockServer.
type Option func(*MockServer)

// WithAuth enables HTTP Basic Auth enforcement on all non-service-root endpoints.
func WithAuth() Option {
	return func(s *MockServer) { s.authEnabled = true }
}

// actionHandler pairs a URL path predicate with a POST action handler.
type actionHandler struct {
	matches func(path string) bool
	handle  func(w http.ResponseWriter, r *http.Request, body []byte)
}

type MockServer struct {
	log            logr.Logger
	addr           string
	handler        http.Handler
	mu             sync.RWMutex
	overrides      map[string]any
	accounts       map[string]string
	authEnabled    bool
	unavailable    bool
	storageError   bool
	actionHandlers []actionHandler
}

func NewMockServer(log logr.Logger, addr string, opts ...Option) *MockServer {
	s := &MockServer{
		addr:      addr,
		log:       log,
		overrides: make(map[string]any),
		// Test credentials only. Account management belongs to the maintenance mock.
		accounts: map[string]string{"foo": "bar", "admin": "adminpass"},
	}

	s.actionHandlers = []actionHandler{
		{
			matches: hasSuffix("/Actions/ComputerSystem.Reset"),
			handle:  s.handleSystemReset,
		},
		{
			matches: hasSuffix("/Actions/Manager.Reset"),
			handle:  s.handleBMCReset,
		},
	}

	for _, opt := range opts {
		opt(s)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/redfish/v1/", s.redfishHandler)
	s.handler = mux
	return s
}

// hasSuffix returns a path predicate that checks for a fixed URL suffix.
func hasSuffix(suffix string) func(string) bool {
	return func(path string) bool { return strings.HasSuffix(path, suffix) }
}

func (s *MockServer) redfishHandler(w http.ResponseWriter, r *http.Request) {
	s.log.Info("Received request", "method", r.Method, "path", r.URL.Path)

	s.mu.RLock()
	unavailable := s.unavailable
	storageError := s.storageError
	s.mu.RUnlock()
	if unavailable {
		http.Error(w, "Service Unavailable", http.StatusServiceUnavailable)
		return
	}
	if storageError && strings.Contains(r.URL.Path, "Storage") {
		http.Error(w, `{"error":{"code":"iLO.2.37.ResourceNotReadyRetry","message":"The resource is not ready."}}`, http.StatusBadRequest)
		return
	}

	// When auth is enabled, the Redfish service root is the only publicly
	// accessible endpoint (gofish fetches it without credentials during
	// ConnectContext). All other requests require valid Basic Auth credentials.
	if s.authEnabled && r.URL.Path != "/redfish/v1/" && r.URL.Path != "/redfish/v1" {
		username, password, ok := r.BasicAuth()
		if !ok || !s.Authenticate(username, password) {
			w.Header().Set("WWW-Authenticate", `Basic realm="redfish"`)
			http.Error(w, "Unauthorized", http.StatusUnauthorized)
			return
		}
	}

	switch r.Method {
	case http.MethodGet:
		s.handleGet(w, r)
	case http.MethodPost:
		s.handlePost(w, r)
	case http.MethodPatch:
		s.handlePatch(w, r)
	case http.MethodDelete:
		s.handleDelete(w, r)
	default:
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
	}
}

func (s *MockServer) handleGet(w http.ResponseWriter, r *http.Request) {
	filePath := resolvePath(r.URL.Path)

	s.mu.RLock()
	cached, hasOverride := s.overrides[filePath]
	var copied any
	if hasOverride {
		copied = deepCopyAny(cached)
	}
	s.mu.RUnlock()

	if hasOverride {
		s.writeJSON(w, http.StatusOK, copied)
		return
	}

	content, err := dataFS.ReadFile(filePath)
	if err != nil {
		http.NotFound(w, r)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	if _, err := w.Write(content); err != nil {
		s.log.Error(err, "Failed to write response")
	}
}

func (s *MockServer) handlePost(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	_ = r.Body.Close()
	if err != nil {
		http.Error(w, "Invalid body", http.StatusBadRequest)
		return
	}

	urlPath := r.URL.Path
	for _, a := range s.actionHandlers {
		if a.matches(urlPath) {
			a.handle(w, r, body)
			return
		}
	}
	s.handleCollectionPost(w, r, body)
}

func (s *MockServer) handleCollectionPost(w http.ResponseWriter, r *http.Request, body []byte) {
	var update map[string]any
	if err := json.Unmarshal(body, &update); err != nil {
		http.Error(w, "Invalid JSON", http.StatusBadRequest)
		return
	}

	urlPath := resolvePath(r.URL.Path)
	s.mu.Lock()
	defer s.mu.Unlock()

	cached, hasOverride := s.overrides[urlPath]
	var base Collection
	if hasOverride {
		switch v := cached.(type) {
		case Collection:
			base = v
		case map[string]any:
			b, err := json.Marshal(v)
			if err != nil {
				http.Error(w, "Corrupt overridden JSON", http.StatusInternalServerError)
				return
			}
			if err := json.Unmarshal(b, &base); err != nil {
				http.Error(w, "Corrupt overridden JSON", http.StatusInternalServerError)
				return
			}
		default:
			http.Error(w, "Corrupt overridden JSON", http.StatusInternalServerError)
			return
		}
	} else {
		data, err := dataFS.ReadFile(urlPath)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		if err := json.Unmarshal(data, &base); err != nil {
			http.Error(w, "Corrupt embedded JSON", http.StatusInternalServerError)
			return
		}
	}

	maxID := 0
	for _, m := range base.Members {
		segment := path.Base(m.OdataID)
		var n int
		if _, err := fmt.Sscanf(segment, "%d", &n); err == nil && n > maxID {
			maxID = n
		}
	}
	newID := fmt.Sprintf("%d", maxID+1)
	location := path.Join(r.URL.Path, newID)
	newMemberPath := resolvePath(location)
	base.Members = append(base.Members, Member{OdataID: location})
	update["Id"] = newID
	update["@odata.id"] = location
	s.overrides[urlPath] = base
	s.overrides[newMemberPath] = update
	s.writeJSON(w, http.StatusCreated, map[string]string{"status": "created"})
}

func (s *MockServer) handlePatch(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	_ = r.Body.Close()
	if err != nil || len(body) == 0 {
		http.Error(w, "Bad Request", http.StatusBadRequest)
		return
	}

	var update map[string]any
	if err := json.Unmarshal(body, &update); err != nil {
		http.Error(w, "Invalid JSON", http.StatusBadRequest)
		return
	}

	filePath := resolvePath(r.URL.Path)
	base, err := s.loadResource(filePath)
	if err != nil {
		s.handleError(w, r, err)
		return
	}
	if _, isCollection := base["Members"]; isCollection {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}

	mergeJSON(base, update)
	s.saveResource(filePath, base)
	w.WriteHeader(http.StatusNoContent)
}

func (s *MockServer) handleDelete(w http.ResponseWriter, r *http.Request) {
	filePath := resolvePath(r.URL.Path)
	base, err := s.loadResource(filePath)
	if err != nil {
		s.handleError(w, r, err)
		return
	}
	if _, isCollection := base["Members"]; isCollection {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	// Hold a single lock for the entire delete + collection update to avoid
	// unsynchronised reads of s.overrides between the two operations.
	s.mu.Lock()
	delete(s.overrides, filePath)

	// get collection of the resource
	collectionPath := path.Dir(filePath)
	cached, hasOverride := s.overrides[collectionPath]
	var collection Collection
	if hasOverride {
		var ok bool
		collection, ok = cached.(Collection)
		if !ok {
			s.mu.Unlock()
			http.Error(w, "Corrupt embedded JSON", http.StatusInternalServerError)
			return
		}
	} else {
		data, err := dataFS.ReadFile(collectionPath + "/index.json")
		if err != nil {
			s.mu.Unlock()
			http.NotFound(w, r)
			return
		}
		if err := json.Unmarshal(data, &collection); err != nil {
			s.mu.Unlock()
			http.Error(w, "Corrupt embedded JSON", http.StatusInternalServerError)
			return
		}
	}
	// remove member from collection
	newMembers := make([]Member, 0)
	for _, member := range collection.Members {
		if member.OdataID != r.URL.Path {
			newMembers = append(newMembers, member)
		}
	}
	s.log.Info("Removing member from collection", "members", newMembers, "collection", collectionPath)
	collection.Members = newMembers
	s.overrides[collectionPath] = collection
	s.mu.Unlock()
	w.WriteHeader(http.StatusNoContent)
}

func (s *MockServer) handleSystemReset(w http.ResponseWriter, r *http.Request, body []byte) {
	basePath := strings.TrimSuffix(r.URL.Path, "/Actions/ComputerSystem.Reset")
	systemPath := resolvePath(basePath)

	resetType, err := s.parseResetType(body, powerOffStates, powerOnStates, powerResetStates)
	if err != nil {
		s.handleError(w, r, err)
		return
	}

	s.mu.Lock()
	base, err := s.loadResourceLocked(systemPath)
	if err != nil {
		s.mu.Unlock()
		s.handleError(w, r, err)
		return
	}

	if s.isLocked(base) {
		s.mu.Unlock()
		s.handleError(w, r, errLocked)
		return
	}

	s.setLocked(base, true)
	s.overrides[systemPath] = base
	s.mu.Unlock()

	switch resetType {
	case "off":
		go s.doPowerOff(systemPath)
	case "on":
		go s.doPowerOn(systemPath)
	case "reset":
		go s.doPowerReset(systemPath)
	}

	s.writeJSON(w, http.StatusAccepted, map[string]string{"status": "Accepted"})
}

func (s *MockServer) handleBMCReset(w http.ResponseWriter, r *http.Request, body []byte) {
	basePath := strings.TrimSuffix(r.URL.Path, "/Actions/Manager.Reset")
	bmcPath := resolvePath(basePath)

	if !containsAny(string(body), powerResetBMCStates) {
		s.handleError(w, r, fmt.Errorf("%w: %s", errBadReset, string(body)))
		return
	}

	s.mu.Lock()
	base, err := s.loadResourceLocked(bmcPath)
	if err != nil {
		s.mu.Unlock()
		s.handleError(w, r, err)
		return
	}

	if s.isLocked(base) {
		s.mu.Unlock()
		s.handleError(w, r, errLocked)
		return
	}

	s.setLocked(base, true)
	s.overrides[bmcPath] = base
	s.mu.Unlock()

	go s.doBMCReset(bmcPath)

	s.writeJSON(w, http.StatusAccepted, map[string]string{"status": "Accepted"})
}

func (s *MockServer) parseResetType(body []byte, offStates, onStates, resetStates []string) (string, error) {
	bodyStr := string(body)
	switch {
	case containsAny(bodyStr, offStates):
		return "off", nil
	case containsAny(bodyStr, onStates):
		return "on", nil
	case containsAny(bodyStr, resetStates):
		return "reset", nil
	default:
		return "", fmt.Errorf("%w: %s", errBadReset, bodyStr)
	}
}

func (s *MockServer) doPowerOff(systemPath string) {
	time.Sleep(50 * time.Millisecond)
	s.mu.Lock()
	defer s.mu.Unlock()

	if base, ok := s.overrides[systemPath].(map[string]any); ok {
		base["PowerState"] = PowerOffState
		s.setLocked(base, false)
		s.log.Info("Powered off the system")
	}
}

func (s *MockServer) doPowerOn(systemPath string) {
	time.Sleep(50 * time.Millisecond)

	s.mu.Lock()
	defer s.mu.Unlock()
	if base, ok := s.overrides[systemPath].(map[string]any); ok {
		base["PowerState"] = PowerOnState
		s.setLocked(base, false)
		s.log.Info("Powered on the system")
	}
}

func (s *MockServer) doPowerReset(systemPath string) {
	time.Sleep(50 * time.Millisecond)
	s.mu.Lock()
	if base, ok := s.overrides[systemPath].(map[string]any); ok {
		base["PowerState"] = PowerOffState
		s.log.Info("Powered off the system")
	}
	s.mu.Unlock()

	time.Sleep(50 * time.Millisecond)

	s.mu.Lock()
	defer s.mu.Unlock()
	if base, ok := s.overrides[systemPath].(map[string]any); ok {
		base["PowerState"] = PowerOnState
		s.setLocked(base, false)
		s.log.Info("Powered on the system")
	}
}

func (s *MockServer) doBMCReset(bmcPath string) {
	// Simulate the BMC being offline during reset.
	time.Sleep(50 * time.Millisecond)

	s.mu.Lock()
	defer s.mu.Unlock()
	if base, ok := s.overrides[bmcPath].(map[string]any); ok {
		s.setLocked(base, false)
		s.log.Info("BMC reset complete")
	}
}

// loadResource loads a resource from override or embedded data.
// Returns a copy that can be safely modified.
func (s *MockServer) loadResource(filePath string) (map[string]any, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.loadResourceLocked(filePath)
}

// loadResourceLocked loads a resource while the caller already holds a lock.
func (s *MockServer) loadResourceLocked(filePath string) (map[string]any, error) {
	if cached, ok := s.overrides[filePath].(map[string]any); ok {
		return deepCopy(cached), nil
	}
	// Collection overrides are stored as Collection structs by handleCollectionPost/handleDelete.
	// Marshal to map[string]any so this path is uniform with the embedded-data path.
	if col, ok := s.overrides[filePath].(Collection); ok {
		b, err := json.Marshal(col)
		if err != nil {
			return nil, fmt.Errorf("%w: marshal collection: %w", errCorruptJSON, err)
		}
		var result map[string]any
		if err := json.Unmarshal(b, &result); err != nil {
			return nil, fmt.Errorf("%w: unmarshal collection: %w", errCorruptJSON, err)
		}
		return result, nil
	}

	data, err := dataFS.ReadFile(filePath)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errNotFound, err)
	}

	var result map[string]any
	if err := json.Unmarshal(data, &result); err != nil {
		return nil, fmt.Errorf("%w: %w", errCorruptJSON, err)
	}

	return result, nil
}

func (s *MockServer) saveResource(filePath string, data map[string]any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.overrides[filePath] = data
}

// checkIfMatchAndSave validates If-Match, writes data, and bumps the ETag atomically.
// Returns the new ETag and true on success; returns "", false when If-Match is stale.
// If username and password are non-empty, s.accounts is updated in the same critical section.
func (s *MockServer) isLocked(resource map[string]any) bool {
	locked, _ := resource["resourceLock"].(string)
	return locked == "Locked"
}

func (s *MockServer) setLocked(resource map[string]any, locked bool) {
	if locked {
		resource["resourceLock"] = "Locked"
	} else {
		delete(resource, "resourceLock")
	}
}

func (s *MockServer) handleError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, errNotFound):
		http.NotFound(w, r)
	case errors.Is(err, errCorruptJSON):
		http.Error(w, err.Error(), http.StatusInternalServerError)
	case errors.Is(err, errLocked):
		http.Error(w, err.Error(), http.StatusConflict)
	case errors.Is(err, errBadReset):
		http.Error(w, err.Error(), http.StatusBadRequest)
	default:
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}

func (s *MockServer) writeJSON(w http.ResponseWriter, status int, data any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	resp, _ := json.MarshalIndent(data, "", "  ")
	if _, err := w.Write(resp); err != nil {
		s.log.Error(err, "Failed to write response")
	}
}

// SetUnavailable toggles the simulated-unavailable mode. When true every request
// returns 503 Service Unavailable, allowing tests to verify BMC connection-error handling.
// SetUnavailable toggles the simulated-unavailable mode. When true every request
// returns 503 Service Unavailable, allowing tests to verify BMC connection-error handling.
func (s *MockServer) SetUnavailable(unavailable bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.unavailable = unavailable
}

// SetStorageError toggles simulated storage-not-ready mode. When true, GET requests to
// any path containing "Storage" (including SimpleStorage) return HTTP 400 with an iLO
// ResourceNotReadyRetry body, reproducing the failure seen on iLO 2.37 nodes where the
// Storage endpoint is not ready after a reset.
func (s *MockServer) SetStorageError(storageError bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.storageError = storageError
}

// Authenticate returns true if username/password match the stored account credentials.
func (s *MockServer) Authenticate(username, password string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	stored, ok := s.accounts[username]
	return ok && stored == password
}

// Start starts the mock server and stops on ctx cancellation.
func (s *MockServer) Start(ctx context.Context) error {
	if s.handler == nil {
		return errors.New("mock redfish handler is nil")
	}

	srv := &http.Server{
		Addr:              s.addr,
		Handler:           s.handler,
		ReadHeaderTimeout: 10 * time.Second,
	}

	go func() {
		s.log.Info("Started mock server", "address", s.addr)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			s.log.Error(err, "Server failed")
		}
	}()

	<-ctx.Done()
	s.log.Info("Shutting down mock server")

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
	defer cancel()

	if err := srv.Shutdown(shutdownCtx); err != nil {
		s.log.Error(err, "Mock server shutdown failed")
	}

	return nil
}

func resolvePath(urlPath string) string {
	trimmed := strings.TrimPrefix(urlPath, "/redfish/v1")
	trimmed = strings.Trim(trimmed, "/")

	if trimmed == "" {
		return "data/index.json"
	}
	if strings.HasSuffix(trimmed, ".json") {
		return path.Join("data", trimmed)
	}
	return path.Join("data", trimmed, "index.json")
}

func deepCopy(m map[string]any) map[string]any {
	c := make(map[string]any)
	for k, v := range m {
		c[k] = deepCopyAny(v)
	}
	return c
}

func deepCopyAny(v any) any {
	switch val := v.(type) {
	case map[string]any:
		return deepCopy(val)
	case []any:
		c := make([]any, len(val))
		for i, elem := range val {
			c[i] = deepCopyAny(elem)
		}
		return c
	case Collection:
		members := make([]Member, len(val.Members))
		copy(members, val.Members)
		return Collection{Members: members}
	default:
		return v
	}
}

func mergeJSON(base, update map[string]any) {
	for k, v := range update {
		if bv, ok := base[k]; ok {
			if bvMap, ok := bv.(map[string]any); ok {
				if vMap, ok := v.(map[string]any); ok {
					mergeJSON(bvMap, vMap)
					continue
				}
			}
		}
		base[k] = v
	}
}

func containsAny(s string, substrs []string) bool {
	return slices.ContainsFunc(substrs, func(sub string) bool {
		return strings.Contains(s, sub)
	})
}
