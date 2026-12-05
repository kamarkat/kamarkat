package emulator

import (
	"bufio"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// TrinoQueryEvent captures a JSON query-event record emitted by Trino 484's
// built-in `trino-http-event-listener` plugin (`QueryCreatedEvent` / `QueryCompletedEvent`).
type TrinoQueryEvent struct {
	RecordedAt time.Time       `json:"recordedAt"`
	EventType  string          `json:"eventType,omitempty"`
	QueryID    string          `json:"queryId,omitempty"`
	State      string          `json:"state,omitempty"`
	User       string          `json:"user,omitempty"`
	TraceToken string          `json:"traceToken,omitempty"`
	Raw        json.RawMessage `json:"raw"`
}

// QueryEventStore persists Trino query events on disk at <stateDir>/lakehouse/query-events.jsonl
// (never in the bounded 500-entry EventLog ring) so records survive Trino restarts and honor
// retention >= declared resolutionWindowMinutes + margin until explicit reset/down.
type QueryEventStore struct {
	mu               sync.Mutex
	filePath         string
	retention        time.Duration
}

// NewQueryEventStore constructs a durable JSONL store under stateDir/lakehouse/query-events.jsonl.
func NewQueryEventStore(stateDir string, retention time.Duration) (*QueryEventStore, error) {
	if retention <= 0 {
		retention = (1440 + 60) * time.Minute // default 24h resolution window + 60m margin
	}
	p := filepath.Join(stateDir, "lakehouse", "query-events.jsonl")
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return nil, err
	}
	return &QueryEventStore{
		filePath:  p,
		retention: retention,
	}, nil
}

// Path returns the on-disk JSONL file path.
func (s *QueryEventStore) Path() string {
	return s.filePath
}

// Retention returns the active retention duration.
func (s *QueryEventStore) Retention() time.Duration {
	return s.retention
}

// Append parses key fields from Trino's JSON payload (context.traceToken, metadata.queryId, etc.)
// and appends the record atomically to query-events.jsonl.
func (s *QueryEventStore) Append(raw []byte) (TrinoQueryEvent, error) {
	var parsed struct {
		Metadata struct {
			QueryID    string `json:"queryId"`
			QueryState string `json:"queryState"`
		} `json:"metadata"`
		Context struct {
			User       string `json:"user"`
			TraceToken string `json:"traceToken"`
		} `json:"context"`
		Statistics struct {
			CompletedSplits int64 `json:"completedSplits"`
		} `json:"statistics"`
	}
	_ = json.Unmarshal(raw, &parsed)

	evType := "QueryCreatedEvent"
	if parsed.Metadata.QueryState != "" && parsed.Metadata.QueryState != "QUEUED" && parsed.Metadata.QueryState != "RUNNING" {
		evType = "QueryCompletedEvent"
	}

	rec := TrinoQueryEvent{
		RecordedAt: time.Now().UTC(),
		EventType:  evType,
		QueryID:    parsed.Metadata.QueryID,
		State:      parsed.Metadata.QueryState,
		User:       parsed.Context.User,
		TraceToken: parsed.Context.TraceToken,
		Raw:        json.RawMessage(append([]byte(nil), raw...)),
	}
	line, err := json.Marshal(rec)
	if err != nil {
		return TrinoQueryEvent{}, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if err := os.MkdirAll(filepath.Dir(s.filePath), 0o755); err != nil {
		return TrinoQueryEvent{}, err
	}
	f, err := os.OpenFile(s.filePath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return TrinoQueryEvent{}, err
	}
	defer f.Close()
	_, err = f.Write(append(line, '\n'))
	return rec, err
}

// List reads retained records (filtering out entries older than Retention) and optionally
// filters by traceToken or queryId.
func (s *QueryEventStore) List(traceToken, queryID string) ([]TrinoQueryEvent, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f, err := os.Open(s.filePath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	defer f.Close()

	cutoff := time.Now().UTC().Add(-s.retention)
	var out []TrinoQueryEvent
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 8*1024*1024)
	for sc.Scan() {
		var rec TrinoQueryEvent
		if err := json.Unmarshal(sc.Bytes(), &rec); err != nil {
			continue
		}
		if !rec.RecordedAt.IsZero() && rec.RecordedAt.Before(cutoff) {
			continue
		}
		if traceToken != "" && rec.TraceToken != traceToken {
			continue
		}
		if queryID != "" && rec.QueryID != queryID {
			continue
		}
		out = append(out, rec)
	}
	return out, sc.Err()
}

// Reset truncates query-events.jsonl (called on `/__emu/reset` and `kakt emu down`).
func (s *QueryEventStore) Reset() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := os.Remove(s.filePath); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// RegisterRoutes mounts the Trino http-event-listener ingestion and query endpoints.
func (s *QueryEventStore) RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /__emu/lakehouse/query-events", func(w http.ResponseWriter, r *http.Request) {
		var payload json.RawMessage
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		rec, err := s.Append(payload)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		writeJSONResp(w, http.StatusAccepted, map[string]any{"recorded": true, "queryId": rec.QueryID, "traceToken": rec.TraceToken})
	})
	mux.HandleFunc("GET /__emu/lakehouse/query-events", func(w http.ResponseWriter, r *http.Request) {
		items, err := s.List(r.URL.Query().Get("traceToken"), r.URL.Query().Get("queryId"))
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		writeJSONResp(w, http.StatusOK, map[string]any{
			"retentionMinutes": int(s.retention.Minutes()),
			"events":           items,
		})
	})
}
