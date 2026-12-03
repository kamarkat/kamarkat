package emulator

import (
	"sync"
	"time"
)

// EventRecord captures an observable emulator event (network policy denial,
// admission rejection, fault injection, or workload lifecycle transition).
type EventRecord struct {
	Timestamp time.Time         `json:"timestamp"`
	Kind      string            `json:"kind"` // network_denied | network_allowed | admission_denied | workload | fault | auth
	Namespace string            `json:"namespace,omitempty"`
	Pod       string            `json:"pod,omitempty"`
	Job       string            `json:"job,omitempty"`
	Target    string            `json:"target,omitempty"`
	Policy    string            `json:"policy,omitempty"`
	Message   string            `json:"message"`
	Fields    map[string]string `json:"fields,omitempty"`
}

// EventLog is a bounded, thread-safe ring buffer of EventRecords.
type EventLog struct {
	mu      sync.RWMutex
	max     int
	records []EventRecord
}

// NewEventLog constructs an EventLog retaining up to max entries.
func NewEventLog(max int) *EventLog {
	if max <= 0 {
		max = 500
	}
	return &EventLog{max: max}
}

// Record appends an event, stamping Timestamp if unset.
func (l *EventLog) Record(ev EventRecord) {
	if ev.Timestamp.IsZero() {
		ev.Timestamp = time.Now().UTC()
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.records) >= l.max {
		copy(l.records, l.records[1:])
		l.records[len(l.records)-1] = ev
		return
	}
	l.records = append(l.records, ev)
}

// List returns recorded events optionally filtered by kind.
func (l *EventLog) List(kind string) []EventRecord {
	l.mu.RLock()
	defer l.mu.RUnlock()
	var out []EventRecord
	for _, r := range l.records {
		if kind == "" || r.Kind == kind {
			out = append(out, r)
		}
	}
	return out
}

// Reset clears all recorded events.
func (l *EventLog) Reset() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.records = nil
}
