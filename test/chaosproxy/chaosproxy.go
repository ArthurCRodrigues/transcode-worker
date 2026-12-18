// Package chaosproxy is a fault-injecting HTTP reverse proxy for the chaos
// tests. Workers talk to the orchestrator through it; it injects the network
// failures a home LAN produces (Wi-Fi drops, a NAS rebooting, a sleeping
// router), each with a configurable probability:
//
//   - latency: base + uniform jitter, on top of any other outcome
//   - error:   502/503 without forwarding (a crashed reverse proxy)
//   - reset:   connection reset before forwarding (the request never arrives)
//   - blackhole: hold the request without forwarding until the client gives up
//     (or BlackholeMax / Heal), then reset (a frozen NAS)
//   - drop:    forward, then reset: the orchestrator PROCESSED the request but
//     the answer is lost (the case that tests idempotency and reconciliation)
//   - corrupt: forward, then send a truncated or garbled body
//
// plus Partition(d)/Heal() to cut all traffic for a while.
//
// Decisions come from a seeded PCG and every request consumes the same number
// of random draws, so the n-th request always gets the same fault for a given
// seed and configuration. (Which request is the n-th depends on goroutine
// scheduling, so a seed reproduces the fault schedule, not the exact
// interleaving.) Every injected fault is counted for the chaos report.
package chaosproxy

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Faults are per-request fault probabilities. LatencyProb is independent;
// the other probabilities are mutually exclusive outcomes and must sum to <= 1.
type Faults struct {
	LatencyProb   float64
	LatencyBase   time.Duration
	LatencyJitter time.Duration

	ErrorProb        float64
	ResetProb        float64
	BlackholeProb    float64
	BlackholeMax     time.Duration // default 30s
	DropResponseProb float64
	CorruptProb      float64
}

// Validate checks the probabilities.
func (f Faults) Validate() error {
	ps := map[string]float64{
		"LatencyProb": f.LatencyProb, "ErrorProb": f.ErrorProb, "ResetProb": f.ResetProb,
		"BlackholeProb": f.BlackholeProb, "DropResponseProb": f.DropResponseProb, "CorruptProb": f.CorruptProb,
	}
	for name, p := range ps {
		if p < 0 || p > 1 {
			return fmt.Errorf("%s must be within [0,1], got %v", name, p)
		}
	}
	if sum := f.ErrorProb + f.ResetProb + f.BlackholeProb + f.DropResponseProb + f.CorruptProb; sum > 1+1e-9 {
		return fmt.Errorf("exclusive fault probabilities sum to %v > 1", sum)
	}
	if f.LatencyBase < 0 || f.LatencyJitter < 0 || f.BlackholeMax < 0 {
		return errors.New("durations must not be negative")
	}
	return nil
}

// Scale returns f with every probability multiplied by k (clamped to [0,1]).
func (f Faults) Scale(k float64) Faults {
	c := func(p float64) float64 { return min(1, max(0, p*k)) }
	f.LatencyProb, f.ErrorProb, f.ResetProb = c(f.LatencyProb), c(f.ErrorProb), c(f.ResetProb)
	f.BlackholeProb, f.DropResponseProb, f.CorruptProb = c(f.BlackholeProb), c(f.DropResponseProb), c(f.CorruptProb)
	return f
}

// Options configures a Proxy.
type Options struct {
	// Target is the upstream base URL, e.g. "http://127.0.0.1:8080".
	Target string
	// Seed seeds the fault RNG (0 = 1; always pass the experiment's seed).
	Seed   uint64
	Faults Faults
	// Transport for upstream requests (default: a dedicated keep-alive transport).
	Transport http.RoundTripper
	Logger    *slog.Logger
}

// Stats counts requests and injected faults.
type Stats struct {
	Requests       int64 `json:"requests"`
	Forwarded      int64 `json:"forwarded"`
	Delivered      int64 `json:"delivered"` // responses relayed intact
	Latency        int64 `json:"latency"`
	Error502       int64 `json:"error_502"`
	Error503       int64 `json:"error_503"`
	Reset          int64 `json:"reset"`
	Blackhole      int64 `json:"blackhole"`
	DropResponse   int64 `json:"drop_response"`
	Truncated      int64 `json:"truncated"`
	Garbled        int64 `json:"garbled"`
	Partitioned    int64 `json:"partitioned"` // requests refused during a partition
	Partitions     int64 `json:"partitions"`
	UpstreamErrors int64 `json:"upstream_errors"` // upstream itself failed (mirrored as a reset)
	PartitionTime  time.Duration
}

// Injected is the total number of faulty outcomes (latency excluded).
func (s Stats) Injected() int64 {
	return s.Error502 + s.Error503 + s.Reset + s.Blackhole + s.DropResponse + s.Truncated + s.Garbled + s.Partitioned
}

func (s Stats) String() string {
	return fmt.Sprintf("requests=%d delivered=%d latency=%d err502=%d err503=%d reset=%d blackhole=%d drop_response=%d truncated=%d garbled=%d partitions=%d (%s, %d refused) upstream_errors=%d",
		s.Requests, s.Delivered, s.Latency, s.Error502, s.Error503, s.Reset, s.Blackhole, s.DropResponse,
		s.Truncated, s.Garbled, s.Partitions, s.PartitionTime.Round(100*time.Millisecond), s.Partitioned, s.UpstreamErrors)
}

// Proxy is the fault-injecting reverse proxy. It is an http.Handler.
type Proxy struct {
	target    *url.URL
	transport http.RoundTripper
	log       *slog.Logger

	mu             sync.Mutex
	faults         Faults
	rng            *rand.Rand
	partitionUntil time.Time
	partitionStart time.Time
	partitionTotal time.Duration
	heal           chan struct{} // closed by Heal to release blackholed requests

	requests, forwarded, delivered               atomic.Int64
	latency, e502, e503, reset, blackhole        atomic.Int64
	drop, truncated, garbled, partitioned, upErr atomic.Int64
	partitions                                   atomic.Int64
}

// New creates a Proxy.
func New(o Options) (*Proxy, error) {
	u, err := url.Parse(o.Target)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return nil, fmt.Errorf("invalid target %q", o.Target)
	}
	if err := o.Faults.Validate(); err != nil {
		return nil, err
	}
	if o.Transport == nil {
		o.Transport = &http.Transport{
			Proxy:               nil,
			DialContext:         (&net.Dialer{Timeout: 5 * time.Second}).DialContext,
			MaxIdleConnsPerHost: 32,
			IdleConnTimeout:     30 * time.Second,
		}
	}
	if o.Logger == nil {
		o.Logger = slog.New(slog.DiscardHandler)
	}
	seed := o.Seed
	if seed == 0 {
		seed = 1
	}
	return &Proxy{
		target:    u,
		transport: o.Transport,
		log:       o.Logger,
		faults:    o.Faults,
		rng:       rand.New(rand.NewPCG(seed, seed*0x2545f4914f6cdd1d+1)),
		heal:      make(chan struct{}),
	}, nil
}

// SetFaults replaces the fault configuration (Faults{} turns faults off).
func (p *Proxy) SetFaults(f Faults) error {
	if err := f.Validate(); err != nil {
		return err
	}
	p.mu.Lock()
	p.faults = f
	p.mu.Unlock()
	return nil
}

// Faults returns the current configuration.
func (p *Proxy) Faults() Faults {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.faults
}

// Partition makes every request fail (connection reset) for d.
func (p *Proxy) Partition(d time.Duration) {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	if !now.Before(p.partitionUntil) {
		p.partitionStart = now
		p.partitions.Add(1)
	} else {
		p.partitionTotal -= p.partitionUntil.Sub(now) // re-extend: count only once
	}
	p.partitionUntil = now.Add(d)
	p.partitionTotal += d
	p.log.Info("network partition", "duration", d)
}

// Heal ends a partition early and releases blackholed requests.
func (p *Proxy) Heal() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if now := time.Now(); now.Before(p.partitionUntil) {
		p.partitionTotal -= p.partitionUntil.Sub(now)
		p.partitionUntil = time.Time{}
	}
	close(p.heal)
	p.heal = make(chan struct{})
}

// Partitioned reports whether a partition is in effect.
func (p *Proxy) Partitioned() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return time.Now().Before(p.partitionUntil)
}

// Stats returns the counters.
func (p *Proxy) Stats() Stats {
	p.mu.Lock()
	pt := p.partitionTotal
	if now := time.Now(); now.Before(p.partitionUntil) {
		pt -= p.partitionUntil.Sub(now) // not elapsed yet
	}
	p.mu.Unlock()
	return Stats{
		Requests: p.requests.Load(), Forwarded: p.forwarded.Load(), Delivered: p.delivered.Load(),
		Latency: p.latency.Load(), Error502: p.e502.Load(), Error503: p.e503.Load(), Reset: p.reset.Load(),
		Blackhole: p.blackhole.Load(), DropResponse: p.drop.Load(), Truncated: p.truncated.Load(),
		Garbled: p.garbled.Load(), Partitioned: p.partitioned.Load(), Partitions: p.partitions.Load(),
		UpstreamErrors: p.upErr.Load(), PartitionTime: pt,
	}
}

type outcome int

const (
	pass outcome = iota
	injectError
	injectReset
	injectBlackhole
	injectDrop
	injectCorrupt
)

type decision struct {
	latency     time.Duration
	outcome     outcome
	flavor      bool // 503 vs 502; garble vs truncate
	subSeed     uint64
	partitioned bool
	blackMax    time.Duration
	heal        <-chan struct{}
}

// decide draws exactly five random numbers per request, whatever the
// configuration, so the fault sequence stays aligned with the request count.
func (p *Proxy) decide() decision {
	p.mu.Lock()
	defer p.mu.Unlock()
	f := p.faults
	uLat, uJit, uFault, uFlavor, sub := p.rng.Float64(), p.rng.Float64(), p.rng.Float64(), p.rng.Float64(), p.rng.Uint64()
	d := decision{flavor: uFlavor < 0.5, subSeed: sub, heal: p.heal, blackMax: f.BlackholeMax}
	if d.blackMax <= 0 {
		d.blackMax = 30 * time.Second
	}
	if time.Now().Before(p.partitionUntil) {
		d.partitioned = true
		return d
	}
	if uLat < f.LatencyProb {
		d.latency = f.LatencyBase + time.Duration(uJit*float64(f.LatencyJitter))
	}
	acc := 0.0
	for _, c := range []struct {
		p float64
		o outcome
	}{{f.ErrorProb, injectError}, {f.ResetProb, injectReset}, {f.BlackholeProb, injectBlackhole},
		{f.DropResponseProb, injectDrop}, {f.CorruptProb, injectCorrupt}} {
		acc += c.p
		if uFault < acc {
			d.outcome = c.o
			break
		}
	}
	return d
}

const maxBody = 16 << 20

// hop-by-hop headers are not forwarded.
var hopHeaders = []string{"Connection", "Proxy-Connection", "Keep-Alive", "Proxy-Authenticate",
	"Proxy-Authorization", "Te", "Trailer", "Transfer-Encoding", "Upgrade"}

func copyHeaders(dst, src http.Header) {
	for k, vv := range src {
		dst[k] = append([]string(nil), vv...)
	}
	for _, h := range hopHeaders {
		dst.Del(h)
	}
	if c := src.Get("Connection"); c != "" {
		for _, f := range strings.Split(c, ",") {
			dst.Del(strings.TrimSpace(f))
		}
	}
}

// ServeHTTP implements http.Handler.
func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p.requests.Add(1)
	// Read the body first: besides being needed to forward it, reaching EOF
	// lets net/http notice when the client hangs up (r.Context() is then
	// cancelled), which ends blackholes and latency waits promptly.
	body, err := io.ReadAll(io.LimitReader(r.Body, maxBody))
	if err != nil {
		resetConn(w, true)
		return
	}
	d := p.decide()
	if d.partitioned {
		p.partitioned.Add(1)
		resetConn(w, true)
		return
	}
	if d.latency > 0 {
		p.latency.Add(1)
		t := time.NewTimer(d.latency)
		select {
		case <-t.C:
		case <-r.Context().Done():
			t.Stop()
			return
		}
	}
	switch d.outcome {
	case injectError:
		code := http.StatusBadGateway
		if d.flavor {
			code = http.StatusServiceUnavailable
			p.e503.Add(1)
		} else {
			p.e502.Add(1)
		}
		http.Error(w, "chaosproxy: injected "+http.StatusText(code), code)
		return
	case injectReset:
		p.reset.Add(1)
		resetConn(w, true)
		return
	case injectBlackhole:
		p.blackhole.Add(1)
		t := time.NewTimer(d.blackMax)
		select {
		case <-t.C:
		case <-r.Context().Done():
		case <-d.heal:
		}
		t.Stop()
		resetConn(w, true)
		return
	}

	out, err := http.NewRequestWithContext(r.Context(), r.Method, p.target.Scheme+"://"+p.target.Host+r.URL.RequestURI(), bytes.NewReader(body))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	copyHeaders(out.Header, r.Header)
	p.forwarded.Add(1)
	resp, err := p.transport.RoundTrip(out)
	if err != nil {
		// The orchestrator dropped the connection (or is down): mirror it.
		p.upErr.Add(1)
		resetConn(w, true)
		return
	}
	respBody, err := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	resp.Body.Close()
	if err != nil {
		p.upErr.Add(1)
		resetConn(w, true)
		return
	}

	switch d.outcome {
	case injectDrop:
		p.drop.Add(1)
		resetConn(w, true)
		return
	case injectCorrupt:
		copyHeaders(w.Header(), resp.Header)
		w.Header().Set("Content-Length", fmt.Sprint(len(respBody)))
		if d.flavor || len(respBody) < 2 {
			p.garbled.Add(1)
			junk := garble(respBody, d.subSeed)
			w.WriteHeader(resp.StatusCode)
			_, _ = w.Write(junk)
			return
		}
		p.truncated.Add(1)
		w.WriteHeader(resp.StatusCode)
		_, _ = w.Write(respBody[:len(respBody)/2])
		_ = http.NewResponseController(w).Flush()
		resetConn(w, false) // graceful close: the client sees a short body
		return
	}
	copyHeaders(w.Header(), resp.Header)
	w.Header().Set("Content-Length", fmt.Sprint(len(respBody)))
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(respBody)
	p.delivered.Add(1)
}

// garble returns deterministic junk of the same length that is not valid JSON.
func garble(b []byte, seed uint64) []byte {
	r := rand.New(rand.NewPCG(seed, ^seed))
	out := make([]byte, max(len(b), 1))
	const alphabet = "{}[]\":,xyz0123456789\x00\xff"
	for i := range out {
		out[i] = alphabet[r.IntN(len(alphabet))]
	}
	out[0] = '}' // never starts like a JSON value
	return out
}

// resetConn closes the client connection without (more of) a response. With
// rst, SO_LINGER=0 makes the peer see "connection reset by peer".
func resetConn(w http.ResponseWriter, rst bool) {
	conn, buf, err := http.NewResponseController(w).Hijack()
	if err != nil {
		panic(http.ErrAbortHandler) // HTTP/2 or a recorder: abort the stream
	}
	if !rst && buf != nil {
		_ = buf.Flush()
	}
	if tc, ok := conn.(*net.TCPConn); ok && rst {
		_ = tc.SetLinger(0)
	}
	_ = conn.Close()
}
