package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ArthurCRodrigues/transcode-worker/pkg/protocol"
)

func newClient(t *testing.T, base string, mod ...func(*Options)) *Client {
	t.Helper()
	o := Options{BaseURL: base, WorkerID: "pc-1", Timeout: 2 * time.Second}
	for _, m := range mod {
		m(&o)
	}
	c, err := New(o)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func server(t *testing.T, h http.HandlerFunc) *httptest.Server {
	t.Helper()
	s := httptest.NewServer(h)
	t.Cleanup(s.Close)
	return s
}

func TestHeadersBodiesAndPaths(t *testing.T) {
	type seen struct {
		method, path string
		header       http.Header
		body         map[string]any
	}
	reqs := make(chan seen, 10)
	s := server(t, func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		reqs <- seen{r.Method, r.URL.EscapedPath(), r.Header.Clone(), body}
		if r.URL.Path == protocol.PathSync {
			io.WriteString(w, `{"ack":true,"assigned_job":{"job_id":"j1","input":{"source_url":"raw/a.mkv"}},"unknown_field":1}`)
		}
	})
	c := newClient(t, s.URL+"/", func(o *Options) { o.AuthToken = "tok"; o.UserAgent = "transcode-worker/1.2.3" })
	ctx := context.Background()

	if _, err := c.Register(ctx, protocol.RegisterRequest{WorkerID: "pc-1", Capabilities: []string{"h264"}}); err != nil {
		t.Fatal(err)
	}
	resp, err := c.Sync(ctx, protocol.SyncRequest{WorkerID: "pc-1", Status: protocol.StatusIdle})
	if err != nil {
		t.Fatal(err)
	}
	if !resp.Ack || resp.AssignedJob == nil || resp.AssignedJob.JobID != "j1" || resp.AssignedJob.Input.SourceURL != "raw/a.mkv" {
		t.Fatalf("bad sync response: %+v", resp)
	}
	if err := c.UpdateJob(ctx, "j1", protocol.JobUpdateRequest{WorkerID: "pc-1", Status: protocol.JobProcessing, Progress: 50}); err != nil {
		t.Fatal(err)
	}
	if err := c.Finalize(ctx, "j1", protocol.FinalizeRequest{WorkerID: "pc-1", Status: protocol.JobCompleted}); err != nil {
		t.Fatal(err)
	}

	want := []struct{ method, path, bodyKey string }{
		{"POST", protocol.PathRegister, "capabilities"},
		{"POST", protocol.PathSync, "status"},
		{"PATCH", "/api/v1/jobs/j1", "progress"},
		{"POST", "/api/v1/jobs/j1/finalize", "status"},
	}
	for _, w := range want {
		got := <-reqs
		if got.method != w.method || got.path != w.path {
			t.Errorf("got %s %s, want %s %s", got.method, got.path, w.method, w.path)
		}
		if _, ok := got.body[w.bodyKey]; !ok {
			t.Errorf("%s: body lacks %q: %v", w.path, w.bodyKey, got.body)
		}
		h := got.header
		for k, v := range map[string]string{
			"Content-Type":                 "application/json",
			"Accept":                       "application/json",
			"User-Agent":                   "transcode-worker/1.2.3",
			protocol.HeaderWorkerID:        "pc-1",
			protocol.HeaderProtocolVersion: "1",
			"Authorization":                "Bearer tok",
		} {
			if h.Get(k) != v {
				t.Errorf("%s: header %s = %q, want %q", w.path, k, h.Get(k), v)
			}
		}
	}

	// No token -> no Authorization header; default user agent.
	c2 := newClient(t, s.URL)
	if _, err := c2.Sync(ctx, protocol.SyncRequest{}); err != nil {
		t.Fatal(err)
	}
	got := <-reqs
	if got.header.Get("Authorization") != "" || !strings.HasPrefix(got.header.Get("User-Agent"), "transcode-worker") {
		t.Fatalf("unexpected headers: %v", got.header)
	}
}

func TestStatusClassification(t *testing.T) {
	var code atomic.Int64
	s := server(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(int(code.Load()))
		io.WriteString(w, "  nope\n\x00details  ")
	})
	c := newClient(t, s.URL)
	ctx := context.Background()
	call := map[string]func() error{
		OpRegister: func() error { _, err := c.Register(ctx, protocol.RegisterRequest{}); return err },
		OpSync:     func() error { _, err := c.Sync(ctx, protocol.SyncRequest{}); return err },
		OpUpdate:   func() error { return c.UpdateJob(ctx, "job-1", protocol.JobUpdateRequest{}) },
		OpFinalize: func() error { return c.Finalize(ctx, "job-1", protocol.FinalizeRequest{}) },
	}
	type want struct{ notRegistered, jobGone, auth, permanent bool }
	cases := []struct {
		op   string
		code int
		want want
	}{
		{OpSync, 404, want{notRegistered: true, permanent: true}},
		{OpRegister, 404, want{permanent: true}},
		{OpUpdate, 404, want{permanent: true}},
		{OpFinalize, 404, want{permanent: true}},
		{OpUpdate, 409, want{jobGone: true, permanent: true}},
		{OpUpdate, 410, want{jobGone: true, permanent: true}},
		{OpFinalize, 409, want{jobGone: true, permanent: true}},
		{OpFinalize, 410, want{jobGone: true, permanent: true}},
		{OpSync, 409, want{permanent: true}},
		{OpFinalize, 400, want{permanent: true}},
		{OpFinalize, 422, want{permanent: true}},
		{OpSync, 401, want{auth: true}},
		{OpFinalize, 403, want{auth: true}},
		{OpFinalize, 408, want{}},
		{OpSync, 429, want{}},
		{OpFinalize, 500, want{}},
		{OpSync, 502, want{}},
		{OpRegister, 503, want{}},
		{OpSync, 302, want{}}, // redirects are not followed; config problem, keep retrying
	}
	for _, tc := range cases {
		code.Store(int64(tc.code))
		err := call[tc.op]()
		var se *StatusError
		if !errors.As(err, &se) || se.Code != tc.code || se.Op != tc.op {
			t.Fatalf("%s %d: want StatusError, got %v", tc.op, tc.code, err)
		}
		if se.Body != "nope  details" {
			t.Errorf("body not cleaned: %q", se.Body)
		}
		got := want{IsNotRegistered(err), IsJobGone(err), IsAuth(err), IsPermanent(err)}
		if got != tc.want {
			t.Errorf("%s %d: got %+v, want %+v", tc.op, tc.code, got, tc.want)
		}
		if IsRetryable(err) == IsPermanent(err) {
			t.Errorf("%s %d: retryable and permanent must be exclusive", tc.op, tc.code)
		}
	}
	if !strings.Contains((&StatusError{Op: "sync", Code: 404, Body: "x"}).Error(), "sync: HTTP 404 Not Found: x") {
		t.Error("StatusError message format")
	}
}

func TestErrorBodyTruncated(t *testing.T) {
	s := server(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		io.WriteString(w, strings.Repeat("é", 2000))
	})
	_, err := newClient(t, s.URL).Sync(context.Background(), protocol.SyncRequest{})
	var se *StatusError
	if !errors.As(err, &se) || len(se.Body) > maxErrorBody || len(se.Body) < maxErrorBody-2 || !strings.HasPrefix(se.Body, "é") {
		t.Fatalf("body len %d: %v", len(se.Body), err)
	}
}

func TestEmptyGarbageAndLargeBodies(t *testing.T) {
	var body atomic.Value
	s := server(t, func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, body.Load().(string))
	})
	c := newClient(t, s.URL)
	ctx := context.Background()

	body.Store("")
	if r, err := c.Sync(ctx, protocol.SyncRequest{}); err != nil || !r.Ack || r.AssignedJob != nil {
		t.Fatalf("empty sync body: %+v %v", r, err)
	}
	if r, err := c.Register(ctx, protocol.RegisterRequest{}); err != nil || r == nil {
		t.Fatalf("empty register body: %v", err)
	}
	body.Store(" \n ")
	if r, err := c.Sync(ctx, protocol.SyncRequest{}); err != nil || !r.Ack {
		t.Fatalf("whitespace sync body: %+v %v", r, err)
	}

	body.Store(`{"sync_interval_sec": 3, "extra": [1,2]}`)
	if r, err := c.Register(ctx, protocol.RegisterRequest{}); err != nil || r.SyncIntervalSec != 3 {
		t.Fatalf("register: %+v %v", r, err)
	}
	body.Store(`{"ack": false}`)
	if r, err := c.Sync(ctx, protocol.SyncRequest{}); err != nil || r.Ack {
		t.Fatalf("explicit ack=false must be preserved: %+v %v", r, err)
	}

	body.Store("<html>OK</html>")
	if _, err := c.Register(ctx, protocol.RegisterRequest{}); err != nil {
		t.Fatalf("non-JSON register body must be tolerated: %v", err)
	}
	_, err := c.Sync(ctx, protocol.SyncRequest{})
	var de *DecodeError
	if !errors.As(err, &de) || !IsRetryable(err) {
		t.Fatalf("garbage sync body: want retryable DecodeError, got %v", err)
	}
	// Job endpoints ignore the body entirely: an odd body never un-acks a result.
	if err := c.Finalize(ctx, "j", protocol.FinalizeRequest{}); err != nil {
		t.Fatalf("finalize with garbage 2xx body: %v", err)
	}
	if err := c.UpdateJob(ctx, "j", protocol.JobUpdateRequest{}); err != nil {
		t.Fatalf("update with garbage 2xx body: %v", err)
	}

	body.Store(`{"ack":true,"pad":"` + strings.Repeat("x", maxResponseBytes) + `"}`)
	_, err = c.Sync(ctx, protocol.SyncRequest{})
	if !errors.Is(err, ErrResponseTooLarge) || !IsRetryable(err) {
		t.Fatalf("oversized body: %v", err)
	}
	// ...but a 2xx finalize with a huge body is still an acknowledgement.
	if err := c.Finalize(ctx, "j", protocol.FinalizeRequest{}); err != nil {
		t.Fatalf("finalize with huge body: %v", err)
	}
}

func TestHangingServerHonoursTimeouts(t *testing.T) {
	release := make(chan struct{})
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	t.Cleanup(s.Close)
	t.Cleanup(func() { close(release) }) // runs before s.Close

	// Default per-request timeout when ctx has no deadline.
	c := newClient(t, s.URL, func(o *Options) { o.Timeout = 150 * time.Millisecond })
	start := time.Now()
	_, err := c.Sync(context.Background(), protocol.SyncRequest{})
	if el := time.Since(start); el > 2*time.Second {
		t.Fatalf("took %v", el)
	}
	if !IsTimeout(err) || !IsRetryable(err) || IsCanceled(err) {
		t.Fatalf("want retryable timeout, got %v", err)
	}

	// A caller deadline wins over the (long) default timeout.
	c2 := newClient(t, s.URL, func(o *Options) { o.Timeout = time.Hour })
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	start = time.Now()
	err = c2.Finalize(ctx, "j", protocol.FinalizeRequest{})
	if el := time.Since(start); el > 2*time.Second || !IsTimeout(err) || !IsRetryable(err) {
		t.Fatalf("took %v, err %v", el, err)
	}

	// Caller cancellation: retryable, recognisable, not "permanent".
	ctx, cancel = context.WithCancel(context.Background())
	time.AfterFunc(50*time.Millisecond, cancel)
	err = c2.Finalize(ctx, "j", protocol.FinalizeRequest{})
	if !IsCanceled(err) || !IsRetryable(err) || IsPermanent(err) {
		t.Fatalf("cancel: %v", err)
	}
}

func TestConnectionResetAndRefused(t *testing.T) {
	for name, rst := range map[string]bool{"close": false, "rst": true} {
		t.Run(name, func(t *testing.T) {
			s := server(t, func(w http.ResponseWriter, r *http.Request) {
				conn, _, err := w.(http.Hijacker).Hijack()
				if err != nil {
					return
				}
				if tc, ok := conn.(*net.TCPConn); ok && rst {
					_ = tc.SetLinger(0) // close with RST
				}
				conn.Close()
			})
			_, err := newClient(t, s.URL).Sync(context.Background(), protocol.SyncRequest{})
			if err == nil || !IsRetryable(err) {
				t.Fatalf("want retryable error, got %v", err)
			}
			t.Log(err)
		})
	}

	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close()
	start := time.Now()
	_, err = newClient(t, "http://"+addr).Sync(context.Background(), protocol.SyncRequest{})
	if err == nil || !IsRetryable(err) || time.Since(start) > 2*time.Second {
		t.Fatalf("refused: %v after %v", err, time.Since(start))
	}
}

func TestKeepAliveReusesOneConnection(t *testing.T) {
	var newConns atomic.Int64
	var n atomic.Int64
	s := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch n.Add(1) % 4 {
		case 0:
			w.WriteHeader(http.StatusServiceUnavailable)
			io.WriteString(w, strings.Repeat("e", 2000)) // error bodies are drained too
		case 1:
			io.WriteString(w, `{"ack":true}`)
		case 2:
			io.WriteString(w, strings.Repeat(" ", 10000)+`{"ack":true}`)
		case 3:
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	s.Config.ConnState = func(_ net.Conn, st http.ConnState) {
		if st == http.StateNew {
			newConns.Add(1)
		}
	}
	s.Start()
	t.Cleanup(s.Close)

	c := newClient(t, s.URL)
	ctx := context.Background()
	for range 12 {
		_, _ = c.Sync(ctx, protocol.SyncRequest{})
		_ = c.Finalize(ctx, "j", protocol.FinalizeRequest{})
	}
	if got := newConns.Load(); got != 1 {
		t.Fatalf("opened %d connections, want 1 (keep-alive reuse)", got)
	}
}

func TestBaseURLSwitching(t *testing.T) {
	var hitsA, hitsB atomic.Int64
	a := server(t, func(w http.ResponseWriter, r *http.Request) { hitsA.Add(1) })
	b := server(t, func(w http.ResponseWriter, r *http.Request) { hitsB.Add(1) })

	c := newClient(t, a.URL)
	ctx := context.Background()
	if _, err := c.Sync(ctx, protocol.SyncRequest{}); err != nil {
		t.Fatal(err)
	}
	if err := c.SetBaseURL(b.URL + "/"); err != nil {
		t.Fatal(err)
	}
	if c.BaseURL() != b.URL {
		t.Fatalf("BaseURL %q", c.BaseURL())
	}
	if _, err := c.Sync(ctx, protocol.SyncRequest{}); err != nil {
		t.Fatal(err)
	}
	if hitsA.Load() != 1 || hitsB.Load() != 1 {
		t.Fatalf("hits a=%d b=%d", hitsA.Load(), hitsB.Load())
	}
	for _, bad := range []string{"", "nas:8080", "ftp://nas", "http://", "http://nas/?q=1"} {
		if err := c.SetBaseURL(bad); err == nil {
			t.Errorf("SetBaseURL(%q) accepted", bad)
		}
	}
	if c.BaseURL() != b.URL {
		t.Fatal("a rejected URL must not change the base")
	}

	// Concurrent switching and requests are race-free.
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := range 100 {
			u := a.URL
			if i%2 == 1 {
				u = b.URL
			}
			_ = c.SetBaseURL(u)
		}
	}()
	for range 20 {
		_, _ = c.Sync(ctx, protocol.SyncRequest{})
	}
	<-done
}

func TestBaseURLWithPathPrefix(t *testing.T) {
	var path atomic.Value
	s := server(t, func(w http.ResponseWriter, r *http.Request) { path.Store(r.URL.Path) })
	c := newClient(t, s.URL+"/orch/")
	if _, err := c.Sync(context.Background(), protocol.SyncRequest{}); err != nil {
		t.Fatal(err)
	}
	if got := path.Load().(string); got != "/orch"+protocol.PathSync {
		t.Fatalf("path %q", got)
	}
}

func TestNoBaseURLYet(t *testing.T) {
	c, err := New(Options{WorkerID: "pc"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = c.Sync(context.Background(), protocol.SyncRequest{})
	if !errors.Is(err, ErrNoBaseURL) || !IsRetryable(err) {
		t.Fatalf("got %v", err)
	}
}

func TestInvalidRequestsArePermanentAndNotSent(t *testing.T) {
	var hits atomic.Int64
	s := server(t, func(w http.ResponseWriter, r *http.Request) { hits.Add(1) })
	c := newClient(t, s.URL)
	for _, id := range []string{"", "../etc", "a/b", strings.Repeat("x", 200)} {
		if err := c.Finalize(context.Background(), id, protocol.FinalizeRequest{}); !IsPermanent(err) {
			t.Errorf("finalize %q: %v", id, err)
		}
		if err := c.UpdateJob(context.Background(), id, protocol.JobUpdateRequest{}); !IsPermanent(err) {
			t.Errorf("update %q: %v", id, err)
		}
	}
	if hits.Load() != 0 {
		t.Fatal("invalid requests must not reach the server")
	}
}

func TestNonFiniteNumbersDoNotBreakHeartbeat(t *testing.T) {
	var got protocol.SyncRequest
	s := server(t, func(w http.ResponseWriter, r *http.Request) { json.NewDecoder(r.Body).Decode(&got) })
	c := newClient(t, s.URL)
	_, err := c.Sync(context.Background(), protocol.SyncRequest{
		HardwareStats:      protocol.HardwareStats{CPUPercent: math.NaN(), RAMPercent: math.Inf(1)},
		CurrentJobProgress: math.NaN(),
	})
	if err != nil || got.HardwareStats.CPUPercent != 0 || got.HardwareStats.RAMPercent != 0 {
		t.Fatalf("got %+v %v", got, err)
	}
	if err := c.UpdateJob(context.Background(), "j", protocol.JobUpdateRequest{Progress: math.NaN(), Speed: math.Inf(-1)}); err != nil {
		t.Fatal(err)
	}
}

func TestNewValidation(t *testing.T) {
	for name, o := range map[string]Options{
		"no worker id":  {BaseURL: "http://nas"},
		"bad url":       {BaseURL: "nas:8080", WorkerID: "pc"},
		"newline id":    {BaseURL: "http://nas", WorkerID: "pc\nX: y"},
		"newline token": {BaseURL: "http://nas", WorkerID: "pc", AuthToken: "a\r\nb"},
	} {
		if _, err := New(o); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestClassifiersOnOtherErrors(t *testing.T) {
	for _, err := range []error{
		io.EOF, io.ErrUnexpectedEOF, context.DeadlineExceeded, context.Canceled,
		&net.OpError{Op: "dial", Err: errors.New("connection refused")},
		&DecodeError{Op: OpSync, Err: errors.New("x")},
	} {
		if !IsRetryable(err) || IsPermanent(err) {
			t.Errorf("%v: should be retryable", err)
		}
	}
	if IsRetryable(nil) || IsPermanent(nil) || IsNotRegistered(nil) || IsJobGone(nil) || IsAuth(nil) {
		t.Error("nil is nothing")
	}
}

// BenchmarkSync measures one heartbeat round trip over a kept-alive connection.
func BenchmarkSync(b *testing.B) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		io.WriteString(w, `{"ack":true}`)
	}))
	defer s.Close()
	c, err := New(Options{BaseURL: s.URL, WorkerID: "pc-1"})
	if err != nil {
		b.Fatal(err)
	}
	req := protocol.SyncRequest{WorkerID: "pc-1", Status: protocol.StatusIdle, HardwareStats: protocol.HardwareStats{CPUPercent: 12.5, RAMPercent: 40}}
	ctx := context.Background()
	b.ReportAllocs()
	for b.Loop() {
		if _, err := c.Sync(ctx, req); err != nil {
			b.Fatal(err)
		}
	}
}
