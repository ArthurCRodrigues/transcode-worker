package chaosproxy

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type upstream struct {
	*httptest.Server
	hits atomic.Int64
}

func newUpstream(t *testing.T) *upstream {
	t.Helper()
	u := &upstream{}
	u.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u.hits.Add(1)
		body, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Upstream", "yes")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(map[string]string{
			"method": r.Method, "uri": r.URL.RequestURI(), "body": string(body),
			"worker": r.Header.Get("X-Worker-ID"), "padding": strings.Repeat("x", 64),
		})
	}))
	t.Cleanup(u.Close)
	return u
}

func newProxy(t *testing.T, up *upstream, seed uint64, f Faults) (*Proxy, *httptest.Server) {
	t.Helper()
	p, err := New(Options{Target: up.URL, Seed: seed, Faults: f})
	if err != nil {
		t.Fatal(err)
	}
	ps := httptest.NewServer(p)
	t.Cleanup(ps.Close)
	return p, ps
}

// classify sends one POST and names what the client experienced.
func classify(t *testing.T, c *http.Client, url string) string {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, url+"/api/v1/workers/sync?x=1", strings.NewReader(`{"worker_id":"w1"}`))
	req.Header.Set("X-Worker-ID", "w1")
	resp, err := c.Do(req)
	if err != nil {
		var ne interface{ Timeout() bool }
		if errors.As(err, &ne) && ne.Timeout() {
			return "timeout"
		}
		return "reset"
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	switch {
	case err != nil:
		return "truncated"
	case resp.StatusCode == http.StatusBadGateway || resp.StatusCode == http.StatusServiceUnavailable:
		return "http" + resp.Status[:3]
	case !json.Valid(body):
		return "garbled"
	}
	var got map[string]string
	_ = json.Unmarshal(body, &got)
	if got["uri"] != "/api/v1/workers/sync?x=1" || got["body"] != `{"worker_id":"w1"}` || got["worker"] != "w1" || resp.Header.Get("X-Upstream") != "yes" {
		t.Fatalf("request/response not relayed faithfully: %v %v", got, resp.Header)
	}
	return "ok"
}

func client(timeout time.Duration) *http.Client {
	return &http.Client{Timeout: timeout, Transport: &http.Transport{}}
}

func TestPassThrough(t *testing.T) {
	up := newUpstream(t)
	p, ps := newProxy(t, up, 1, Faults{})
	c := client(5 * time.Second)
	for i := 0; i < 20; i++ {
		if got := classify(t, c, ps.URL); got != "ok" {
			t.Fatalf("request %d: %s", i, got)
		}
	}
	st := p.Stats()
	if st.Requests != 20 || st.Delivered != 20 || st.Injected() != 0 {
		t.Fatalf("stats: %s", st)
	}
}

func TestEachFault(t *testing.T) {
	cases := []struct {
		name         string
		faults       Faults
		want         map[string]bool
		reachesOrch  bool
		counter      func(Stats) int64
		clientTimout time.Duration
	}{
		{"error", Faults{ErrorProb: 1}, map[string]bool{"http502": true, "http503": true}, false,
			func(s Stats) int64 { return s.Error502 + s.Error503 }, 0},
		{"reset", Faults{ResetProb: 1}, map[string]bool{"reset": true}, false,
			func(s Stats) int64 { return s.Reset }, 0},
		{"blackhole until client gives up", Faults{BlackholeProb: 1, BlackholeMax: time.Minute}, map[string]bool{"timeout": true}, false,
			func(s Stats) int64 { return s.Blackhole }, 150 * time.Millisecond},
		{"blackhole bounded", Faults{BlackholeProb: 1, BlackholeMax: 50 * time.Millisecond}, map[string]bool{"reset": true}, false,
			func(s Stats) int64 { return s.Blackhole }, 0},
		{"drop response", Faults{DropResponseProb: 1}, map[string]bool{"reset": true}, true,
			func(s Stats) int64 { return s.DropResponse }, 0},
		{"corrupt", Faults{CorruptProb: 1}, map[string]bool{"truncated": true, "garbled": true}, true,
			func(s Stats) int64 { return s.Truncated + s.Garbled }, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			up := newUpstream(t)
			p, ps := newProxy(t, up, 3, tc.faults)
			timeout := tc.clientTimout
			if timeout == 0 {
				timeout = 5 * time.Second
			}
			c := client(timeout)
			seen := map[string]bool{}
			const n = 16
			for i := 0; i < n; i++ {
				got := classify(t, c, ps.URL)
				if !tc.want[got] {
					t.Fatalf("request %d: got %q, want one of %v", i, got, tc.want)
				}
				seen[got] = true
			}
			if len(seen) != len(tc.want) {
				t.Fatalf("saw %v, want all of %v", seen, tc.want)
			}
			if hits := up.hits.Load(); tc.reachesOrch != (hits == n) || (!tc.reachesOrch && hits != 0) {
				t.Fatalf("upstream hits = %d (should reach upstream: %v)", hits, tc.reachesOrch)
			}
			if got := tc.counter(p.Stats()); got != n {
				t.Fatalf("counter = %d, want %d; stats %s", got, n, p.Stats())
			}
		})
	}
}

func TestLatency(t *testing.T) {
	up := newUpstream(t)
	p, ps := newProxy(t, up, 5, Faults{LatencyProb: 1, LatencyBase: 80 * time.Millisecond, LatencyJitter: 40 * time.Millisecond})
	c := client(5 * time.Second)
	start := time.Now()
	if got := classify(t, c, ps.URL); got != "ok" {
		t.Fatal(got)
	}
	if d := time.Since(start); d < 80*time.Millisecond {
		t.Fatalf("latency not injected: %v", d)
	}
	if p.Stats().Latency != 1 {
		t.Fatal("latency not counted")
	}
}

func TestBlackholeReleasedByHeal(t *testing.T) {
	up := newUpstream(t)
	p, ps := newProxy(t, up, 5, Faults{BlackholeProb: 1, BlackholeMax: time.Minute})
	done := make(chan string, 1)
	go func() { done <- classify(t, client(30*time.Second), ps.URL) }()
	time.Sleep(100 * time.Millisecond)
	p.Heal()
	select {
	case got := <-done:
		if got != "reset" {
			t.Fatalf("got %s", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Heal did not release the blackholed request")
	}
}

func TestPartitionAndHeal(t *testing.T) {
	up := newUpstream(t)
	p, ps := newProxy(t, up, 9, Faults{})
	c := client(5 * time.Second)
	p.Partition(300 * time.Millisecond)
	if !p.Partitioned() {
		t.Fatal("not partitioned")
	}
	if got := classify(t, c, ps.URL); got != "reset" {
		t.Fatalf("during partition: %s", got)
	}
	time.Sleep(350 * time.Millisecond)
	if got := classify(t, c, ps.URL); got != "ok" {
		t.Fatalf("after partition: %s", got)
	}
	p.Partition(time.Hour)
	p.Heal()
	if got := classify(t, c, ps.URL); got != "ok" {
		t.Fatalf("after heal: %s", got)
	}
	st := p.Stats()
	if st.Partitions != 2 || st.Partitioned != 1 {
		t.Fatalf("stats: %s", st)
	}
	if st.PartitionTime < 250*time.Millisecond || st.PartitionTime > 2*time.Second {
		t.Fatalf("partition time %v", st.PartitionTime)
	}
}

func TestUpstreamDownIsMirroredAsReset(t *testing.T) {
	up := newUpstream(t)
	p, ps := newProxy(t, up, 1, Faults{})
	up.Close()
	if got := classify(t, client(5*time.Second), ps.URL); got != "reset" {
		t.Fatalf("got %s", got)
	}
	if p.Stats().UpstreamErrors != 1 {
		t.Fatal("upstream error not counted")
	}
}

// sequence records the fault sequence seen by n sequential requests.
func sequence(t *testing.T, seed uint64, f Faults, n int) []string {
	up := newUpstream(t)
	_, ps := newProxy(t, up, seed, f)
	c := client(5 * time.Second)
	out := make([]string, n)
	for i := range out {
		out[i] = classify(t, c, ps.URL)
	}
	return out
}

func TestSeededDeterminism(t *testing.T) {
	f := Faults{ErrorProb: 0.15, ResetProb: 0.15, DropResponseProb: 0.15, CorruptProb: 0.15}
	a := sequence(t, 1234, f, 60)
	b := sequence(t, 1234, f, 60)
	c := sequence(t, 4321, f, 60)
	if strings.Join(a, ",") != strings.Join(b, ",") {
		t.Fatalf("same seed, different sequences:\n%v\n%v", a, b)
	}
	if strings.Join(a, ",") == strings.Join(c, ",") {
		t.Fatal("different seeds produced the same sequence")
	}
}

func TestRates(t *testing.T) {
	up := newUpstream(t)
	p, err := New(Options{Target: up.URL, Seed: 77, Faults: Faults{ErrorProb: 0.3}})
	if err != nil {
		t.Fatal(err)
	}
	// Drive decisions directly: rates are a property of decide().
	errs := 0
	for i := 0; i < 10000; i++ {
		if p.decide().outcome == injectError {
			errs++
		}
	}
	if errs < 2800 || errs > 3200 {
		t.Fatalf("error rate %v, want ~0.3", float64(errs)/10000)
	}
}

func TestValidation(t *testing.T) {
	bad := []Faults{{ErrorProb: 0.6, ResetProb: 0.6}, {LatencyProb: 2}, {ErrorProb: -1}, {LatencyBase: -1}}
	for _, f := range bad {
		if err := f.Validate(); err == nil {
			t.Fatalf("accepted %+v", f)
		}
	}
	if _, err := New(Options{Target: "not a url"}); err == nil {
		t.Fatal("bad target accepted")
	}
	f := Faults{ErrorProb: 0.4, ResetProb: 0.4}.Scale(2)
	if f.ErrorProb != 0.8 {
		t.Fatalf("scale: %+v", f)
	}
}

func TestClientCancellationDuringLatency(t *testing.T) {
	up := newUpstream(t)
	_, ps := newProxy(t, up, 1, Faults{LatencyProb: 1, LatencyBase: time.Minute})
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, ps.URL+"/x", nil)
	start := time.Now()
	if resp, err := http.DefaultClient.Do(req); err == nil {
		resp.Body.Close()
		t.Fatal("expected a timeout")
	}
	if time.Since(start) > 5*time.Second || up.hits.Load() != 0 {
		t.Fatal("cancelled request was forwarded or hung")
	}
}
