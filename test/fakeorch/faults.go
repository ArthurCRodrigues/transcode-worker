package fakeorch

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"time"
)

// Fault makes one endpoint misbehave. Rates are probabilities in [0,1] drawn
// per request from the server's seeded RNG.
type Fault struct {
	// ErrorRate answers 500 WITHOUT processing the request.
	ErrorRate float64
	// DropResponseRate processes the request (state is committed: a job may be
	// assigned, a result accepted) and then loses the answer: half the time
	// the connection is closed with no response, half the time a 500 is sent.
	DropResponseRate float64
	// Latency (plus a uniform random 0..LatencyJitter) is added before processing.
	Latency       time.Duration
	LatencyJitter time.Duration
}

// IsZero reports whether the fault does nothing.
func (f Fault) IsZero() bool { return f == Fault{} }

type faultJSON struct {
	ErrorRate        float64 `json:"error_rate,omitempty"`
	DropResponseRate float64 `json:"drop_response_rate,omitempty"`
	Latency          string  `json:"latency,omitempty"`
	LatencyJitter    string  `json:"latency_jitter,omitempty"`
}

// MarshalJSON encodes durations as Go duration strings ("150ms").
func (f Fault) MarshalJSON() ([]byte, error) {
	j := faultJSON{ErrorRate: f.ErrorRate, DropResponseRate: f.DropResponseRate}
	if f.Latency > 0 {
		j.Latency = f.Latency.String()
	}
	if f.LatencyJitter > 0 {
		j.LatencyJitter = f.LatencyJitter.String()
	}
	return json.Marshal(j)
}

// UnmarshalJSON accepts Go duration strings for latency fields.
func (f *Fault) UnmarshalJSON(b []byte) error {
	var j faultJSON
	if err := json.Unmarshal(b, &j); err != nil {
		return err
	}
	out := Fault{ErrorRate: j.ErrorRate, DropResponseRate: j.DropResponseRate}
	var err error
	if j.Latency != "" {
		if out.Latency, err = time.ParseDuration(j.Latency); err != nil {
			return fmt.Errorf("latency: %w", err)
		}
	}
	if j.LatencyJitter != "" {
		if out.LatencyJitter, err = time.ParseDuration(j.LatencyJitter); err != nil {
			return fmt.Errorf("latency_jitter: %w", err)
		}
	}
	*f = out
	return out.validate()
}

func (f Fault) validate() error {
	for name, p := range map[string]float64{"error_rate": f.ErrorRate, "drop_response_rate": f.DropResponseRate} {
		if p < 0 || p > 1 {
			return fmt.Errorf("%s must be between 0 and 1, got %v", name, p)
		}
	}
	if f.ErrorRate+f.DropResponseRate > 1 {
		return fmt.Errorf("error_rate + drop_response_rate must not exceed 1")
	}
	if f.Latency < 0 || f.LatencyJitter < 0 {
		return fmt.Errorf("latencies must not be negative")
	}
	return nil
}

// SetFault configures fault injection for one endpoint (a zero Fault clears it).
func (s *Server) SetFault(ep Endpoint, f Fault) error {
	if err := f.validate(); err != nil {
		return err
	}
	s.faultMu.Lock()
	defer s.faultMu.Unlock()
	if f.IsZero() {
		delete(s.faults, ep)
	} else {
		s.faults[ep] = f
	}
	return nil
}

// SetFaults replaces the whole fault configuration.
func (s *Server) SetFaults(m map[Endpoint]Fault) error {
	for ep, f := range m {
		if !validEndpoint(ep) {
			return fmt.Errorf("unknown endpoint %q", ep)
		}
		if err := f.validate(); err != nil {
			return fmt.Errorf("%s: %w", ep, err)
		}
	}
	s.faultMu.Lock()
	defer s.faultMu.Unlock()
	s.faults = map[Endpoint]Fault{}
	for ep, f := range m {
		if !f.IsZero() {
			s.faults[ep] = f
		}
	}
	return nil
}

// ClearFaults disables all fault injection.
func (s *Server) ClearFaults() { _ = s.SetFaults(nil) }

// Faults returns the current fault configuration.
func (s *Server) Faults() map[Endpoint]Fault {
	s.faultMu.Lock()
	defer s.faultMu.Unlock()
	out := make(map[Endpoint]Fault, len(s.faults))
	for k, v := range s.faults {
		out[k] = v
	}
	return out
}

func validEndpoint(ep Endpoint) bool {
	for _, e := range Endpoints {
		if e == ep {
			return true
		}
	}
	return false
}

type faultDecision struct {
	latency   time.Duration
	err       bool
	drop      bool
	dropAs500 bool
}

func (s *Server) decideFault(ep Endpoint) faultDecision {
	s.faultMu.Lock()
	f, ok := s.faults[ep]
	var d faultDecision
	if ok {
		d.latency = f.Latency
		if f.LatencyJitter > 0 {
			d.latency += time.Duration(s.rng.Int64N(int64(f.LatencyJitter) + 1))
		}
		u := s.rng.Float64()
		switch {
		case u < f.ErrorRate:
			d.err = true
		case u < f.ErrorRate+f.DropResponseRate:
			d.drop = true
			d.dropAs500 = s.rng.IntN(2) == 0
		}
	}
	s.faultMu.Unlock()
	if !ok {
		return d
	}
	s.mu.Lock()
	if d.latency > 0 {
		s.counters.Faults[string(ep)+".latency"]++
	}
	if d.err {
		s.counters.Faults[string(ep)+".error"]++
	}
	if d.drop {
		s.counters.Faults[string(ep)+".drop"]++
	}
	s.mu.Unlock()
	return d
}

// dropResponse loses the answer to an already-processed request.
func (s *Server) dropResponse(w http.ResponseWriter, as500 bool) {
	if !as500 {
		if conn, _, err := http.NewResponseController(w).Hijack(); err == nil {
			if tc, ok := conn.(*net.TCPConn); ok {
				_ = tc.SetLinger(0) // RST instead of FIN: "connection reset by peer"
			}
			_ = conn.Close()
			return
		}
		// Hijacking unsupported (HTTP/2, recorders): fall back to a 500.
	}
	writeJSON(w, http.StatusInternalServerError, errorBody("injected fault: response lost after processing"))
}
