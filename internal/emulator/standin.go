package emulator

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"
)

// StandInStatus summarizes a running HTTP stand-in and the last Authorization
// header it observed (read via /__emu/standins/{name}, never exposed on the
// stand-in origin itself).
type StandInStatus struct {
	Name              string `json:"name"`
	URL               string `json:"url"`
	LastAuthorization string `json:"lastAuthorization,omitempty"`
	LastStatus        int    `json:"lastStatus,omitempty"`
	RequestCount      int64  `json:"requestCount"`
}

type standInInstance struct {
	name string
	url  string
	ln   net.Listener
	srv  *http.Server

	mu                sync.Mutex
	expectedKey       string
	lastAuthorization string
	lastStatus        int
	requestCount      int64
}

func (s *standInInstance) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	authz := r.Header.Get("Authorization")
	s.mu.Lock()
	expected := s.expectedKey
	got, hasBearer := strings.CutPrefix(strings.TrimSpace(authz), "Bearer ")
	authorized := hasBearer && expected != "" && subtle.ConstantTimeCompare([]byte(strings.TrimSpace(got)), []byte(expected)) == 1

	status := http.StatusUnauthorized
	if authorized {
		status = http.StatusOK
	}
	s.lastAuthorization = authz
	s.lastStatus = status
	s.requestCount++
	s.mu.Unlock()

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if !authorized {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"error":   "unauthorized",
			"standIn": s.name,
		})
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]any{
		"ok":      true,
		"standIn": s.name,
		"results": []any{},
		"id":      "standin-ok",
		"status":  "COMPLETED",
		"output":  map[string]any{},
	})
}

func (s *standInInstance) snapshot() StandInStatus {
	s.mu.Lock()
	defer s.mu.Unlock()
	return StandInStatus{
		Name:              s.name,
		URL:               s.url,
		LastAuthorization: s.lastAuthorization,
		LastStatus:        s.lastStatus,
		RequestCount:      s.requestCount,
	}
}

func (s *standInInstance) reset() {
	s.mu.Lock()
	s.lastAuthorization = ""
	s.lastStatus = 0
	s.requestCount = 0
	s.mu.Unlock()
}

// StandInSet manages all declared local HTTP Bearer stand-ins for an emulator.
type StandInSet struct {
	mu    sync.RWMutex
	items map[string]*standInInstance
}

// StartStandIns binds an isolated HTTP stand-in listener for each entry in cfg.StandIns.
func StartStandIns(cfg Config, vc VarContext) (*StandInSet, error) {
	set := &StandInSet{items: make(map[string]*standInInstance, len(cfg.StandIns))}
	for i, spec := range cfg.StandIns {
		name := strings.TrimSpace(spec.Name)
		key, err := vc.ResolveString(spec.ExpectedKey)
		if err != nil {
			_ = set.Close()
			return nil, fmt.Errorf("standIns[%d] (%s) expectedKey: %w", i, name, err)
		}
		key = strings.TrimSpace(key)
		if key == "" {
			_ = set.Close()
			return nil, fmt.Errorf("standIns[%d] (%s) expectedKey resolved to empty", i, name)
		}
		inst, err := startStandInInstance(name, key)
		if err != nil {
			_ = set.Close()
			return nil, fmt.Errorf("starting stand-in %q: %w", name, err)
		}
		set.items[name] = inst
	}
	return set, nil
}

func startStandInInstance(name, expectedKey string) (*standInInstance, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	inst := &standInInstance{
		name:        name,
		url:         "http://" + ln.Addr().String(),
		ln:          ln,
		expectedKey: expectedKey,
	}
	inst.srv = &http.Server{Handler: inst, ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = inst.srv.Serve(ln) }()
	return inst, nil
}

// URLs returns a copy of active stand-in URLs keyed by name.
func (s *StandInSet) URLs() map[string]string {
	if s == nil {
		return nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if len(s.items) == 0 {
		return nil
	}
	out := make(map[string]string, len(s.items))
	for k, inst := range s.items {
		out[k] = inst.url
	}
	return out
}

// Snapshot returns the status and last received Authorization header for one stand-in.
func (s *StandInSet) Snapshot(name string) (StandInStatus, bool) {
	if s == nil {
		return StandInStatus{}, false
	}
	s.mu.RLock()
	inst, ok := s.items[strings.TrimSpace(name)]
	s.mu.RUnlock()
	if !ok {
		return StandInStatus{}, false
	}
	return inst.snapshot(), true
}

// List returns sorted status records for all active stand-ins.
func (s *StandInSet) List() []StandInStatus {
	if s == nil {
		return nil
	}
	s.mu.RLock()
	names := make([]string, 0, len(s.items))
	for name := range s.items {
		names = append(names, name)
	}
	sort.Strings(names)
	out := make([]StandInStatus, 0, len(names))
	for _, name := range names {
		out = append(out, s.items[name].snapshot())
	}
	s.mu.RUnlock()
	return out
}

// Reset clears recorded request history across all active stand-ins.
func (s *StandInSet) Reset() {
	if s == nil {
		return
	}
	s.mu.RLock()
	for _, inst := range s.items {
		inst.reset()
	}
	s.mu.RUnlock()
}

// ApplyConfig reconciles stand-in expected keys and adds/removes stand-ins in place,
// preserving bound ports for unchanged names.
func (s *StandInSet) ApplyConfig(cfg Config, vc VarContext) error {
	if s == nil {
		return nil
	}
	desired := make(map[string]string, len(cfg.StandIns))
	for i, spec := range cfg.StandIns {
		name := strings.TrimSpace(spec.Name)
		key, err := vc.ResolveString(spec.ExpectedKey)
		if err != nil {
			return fmt.Errorf("standIns[%d] (%s) expectedKey: %w", i, name, err)
		}
		key = strings.TrimSpace(key)
		if key == "" {
			return fmt.Errorf("standIns[%d] (%s) expectedKey resolved to empty", i, name)
		}
		desired[name] = key
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	for name, inst := range s.items {
		if newKey, keep := desired[name]; keep {
			inst.mu.Lock()
			inst.expectedKey = newKey
			inst.mu.Unlock()
		} else {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			_ = inst.srv.Shutdown(ctx)
			cancel()
			delete(s.items, name)
		}
	}
	for name, key := range desired {
		if _, exists := s.items[name]; exists {
			continue
		}
		inst, err := startStandInInstance(name, key)
		if err != nil {
			return fmt.Errorf("starting stand-in %q: %w", name, err)
		}
		s.items[name] = inst
	}
	return nil
}

// Close shuts down all stand-in HTTP servers.
func (s *StandInSet) Close() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	for name, inst := range s.items {
		if inst.srv != nil {
			_ = inst.srv.Shutdown(ctx)
		}
		delete(s.items, name)
	}
	return nil
}
