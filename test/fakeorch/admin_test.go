package fakeorch

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ArthurCRodrigues/transcode-worker/pkg/protocol"
)

func adminDo(t *testing.T, e *env, method, path, body string) (int, []byte) {
	t.Helper()
	req, err := http.NewRequest(method, e.http.URL+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, data
}

func TestAdminEnqueue(t *testing.T) {
	e := newEnv(t, Options{})
	code, body := adminDo(t, e, "POST", "/admin/jobs", `{"input":{"source_url":"movies/a.mkv"},"outputs":[{"resolution":"720p","bitrate":"2800k","codec":"h264","dest_path":"processed/a/720p"}]}`)
	wantCode(t, "enqueue", code, 201)
	var out struct {
		JobID string `json:"job_id"`
	}
	json.Unmarshal(body, &out)
	if out.JobID == "" || e.srv.Snapshot().Job(out.JobID) == nil {
		t.Fatalf("job not created: %s", body)
	}
	code, _ = adminDo(t, e, "POST", "/admin/jobs", `{"job_id":"`+out.JobID+`"}`)
	wantCode(t, "duplicate", code, 409)
	code, _ = adminDo(t, e, "POST", "/admin/jobs", `{"job_id":"../x"}`)
	wantCode(t, "invalid id", code, 400)
	code, _ = adminDo(t, e, "POST", "/admin/jobs", `{"jobid":"typo"}`)
	wantCode(t, "unknown field", code, 400)
}

func TestAdminQuickJob(t *testing.T) {
	root := t.TempDir()
	os.MkdirAll(filepath.Join(root, "movies"), 0o755)
	os.WriteFile(filepath.Join(root, "movies", "My Holiday (2024).mkv"), []byte("x"), 0o644)
	e := newEnv(t, Options{NASRoot: root})

	code, body := adminDo(t, e, "POST", "/admin/jobs/quick", `{"source":"movies/My Holiday (2024).mkv","renditions":["720p","360p"],"segment_time":4}`)
	wantCode(t, "quick", code, 201)
	var out struct {
		JobID string `json:"job_id"`
	}
	json.Unmarshal(body, &out)
	if err := protocol.ValidateJobID(out.JobID); err != nil || !strings.HasPrefix(out.JobID, "My-Holiday--2024-") {
		t.Fatalf("job id %q: %v", out.JobID, err)
	}
	j := e.srv.Snapshot().Job(out.JobID)
	if j.Spec.OutputBase != "processed/My-Holiday--2024-" || len(j.Spec.Outputs) != 2 ||
		j.Spec.Outputs[0].DestPath != "processed/My-Holiday--2024-/720p" || j.Spec.Outputs[0].Bitrate != "2800k" ||
		j.Spec.Outputs[1].Codec != "h264" || j.Spec.HLSSettings.SegmentTime != 4 {
		t.Fatalf("quick job spec: %+v", j.Spec)
	}

	code, body = adminDo(t, e, "POST", "/admin/jobs/quick", `{"source":"movies/missing.mkv"}`)
	if code != 400 || !strings.Contains(string(body), "not found") {
		t.Fatalf("missing source: %d %s", code, body)
	}
	code, _ = adminDo(t, e, "POST", "/admin/jobs/quick", `{"source":"movies/My Holiday (2024).mkv","renditions":["999p"]}`)
	wantCode(t, "bad resolution", code, 400)
	code, _ = adminDo(t, e, "POST", "/admin/jobs/quick", `{"source":"../../etc/passwd"}`)
	wantCode(t, "escaping source", code, 400)

	code, body = adminDo(t, e, "GET", "/admin/sources", "")
	if code != 200 || !strings.Contains(string(body), "movies/My Holiday (2024).mkv") {
		t.Fatalf("sources: %d %s", code, body)
	}
}

func TestBuildQuickJobDefaults(t *testing.T) {
	j, err := BuildQuickJob(QuickJob{Source: "/films/a.b.mp4"})
	if err != nil {
		t.Fatal(err)
	}
	if j.Input.SourceURL != "films/a.b.mp4" || j.OutputBase != "processed/a.b" || len(j.Outputs) != 3 ||
		j.Outputs[0].Resolution != "1080p" || j.Outputs[2].DestPath != "processed/a.b/480p" {
		t.Fatalf("defaults: %+v", j)
	}
	if _, err := BuildQuickJob(QuickJob{}); err == nil {
		t.Fatal("empty source accepted")
	}
	if _, err := BuildQuickJob(QuickJob{Source: "a.mkv", Renditions: []string{"720p", "720p"}}); err == nil {
		t.Fatal("duplicate renditions accepted")
	}
}

func TestAdminStateSummaryRestartDashboard(t *testing.T) {
	root := t.TempDir()
	os.MkdirAll(filepath.Join(root, "processed/x/720p.staging-x"), 0o755)
	e := newEnv(t, Options{NASRoot: root})
	e.enqueue("j1")
	w := e.client("w1")
	w.register()
	w.idle()

	code, body := adminDo(t, e, "GET", "/admin/state", "")
	wantCode(t, "state", code, 200)
	var st State
	if err := json.Unmarshal(body, &st); err != nil {
		t.Fatal(err)
	}
	if len(st.Workers) != 1 || st.Jobs[0].State != JobAssigned {
		t.Fatalf("state: %+v", st)
	}

	code, body = adminDo(t, e, "GET", "/admin/summary", "")
	wantCode(t, "summary", code, 200)
	for _, want := range []string{`"workers":1`, `"assigned":1`, `"all_terminal":false`, `"violations":0`, `"nas_leftovers":["processed/x/720p.staging-x"]`} {
		if !strings.Contains(string(body), want) {
			t.Fatalf("summary %s lacks %s", body, want)
		}
	}

	code, _ = adminDo(t, e, "POST", "/admin/restart?lose_assignments=true", "")
	wantCode(t, "restart", code, 200)
	st2 := e.srv.Snapshot()
	if len(st2.Workers) != 0 || st2.Jobs[0].State != JobQueued || st2.Counters.RestartsLosing != 1 {
		t.Fatalf("after restart: %+v", st2)
	}

	code, body = adminDo(t, e, "GET", "/", "")
	if code != 200 || !strings.Contains(string(body), "<title>fake orchestrator") {
		t.Fatalf("dashboard: %d", code)
	}
	code, _ = adminDo(t, e, "GET", "/nope", "")
	wantCode(t, "unknown path", code, 404)
}

func TestAdminFaults(t *testing.T) {
	e := newEnv(t, Options{})
	code, body := adminDo(t, e, "PUT", "/admin/faults", `{"sync":{"error_rate":0.25,"latency":"10ms","latency_jitter":"5ms"},"finalize":{"drop_response_rate":0.5}}`)
	wantCode(t, "put faults", code, 200)
	f := e.srv.Faults()
	if f[EndpointSync].ErrorRate != 0.25 || f[EndpointSync].Latency != 10*time.Millisecond || f[EndpointFinalize].DropResponseRate != 0.5 {
		t.Fatalf("faults: %+v (%s)", f, body)
	}
	code, _ = adminDo(t, e, "PUT", "/admin/faults", `{"sync":{"error_rate":2}}`)
	wantCode(t, "invalid rate", code, 400)
	code, _ = adminDo(t, e, "PUT", "/admin/faults", `{"bogus":{"error_rate":0.1}}`)
	wantCode(t, "unknown endpoint", code, 400)
	code, _ = adminDo(t, e, "DELETE", "/admin/faults", "")
	wantCode(t, "delete faults", code, 200)
	if len(e.srv.Faults()) != 0 {
		t.Fatal("faults not cleared")
	}
}

func TestFaultErrorDoesNotProcess(t *testing.T) {
	e := newEnv(t, Options{})
	e.enqueue("j1")
	w := e.client("w1")
	if err := e.srv.SetFault(EndpointRegister, Fault{ErrorRate: 1}); err != nil {
		t.Fatal(err)
	}
	wantCode(t, "register under fault", w.register(), 500)
	if len(e.srv.Snapshot().Workers) != 0 {
		t.Fatal("an error fault must not process the request")
	}
	e.srv.ClearFaults()
	wantCode(t, "register", w.register(), 200)
	if n := e.srv.Snapshot().Counters.Faults["register.error"]; n != 1 {
		t.Fatalf("fault counter = %d", n)
	}
}

func TestFaultDropResponseCommitsThenLoses(t *testing.T) {
	e := newEnv(t, Options{Seed: 7})
	e.enqueue("j1")
	w := e.client("w1")
	w.register()
	if err := e.srv.SetFault(EndpointSync, Fault{DropResponseRate: 1}); err != nil {
		t.Fatal(err)
	}
	sawReset, saw500 := false, false
	for i := 0; i < 12 && !(sawReset && saw500); i++ {
		code, err := w.do("POST", protocol.PathSync, protocol.SyncRequest{WorkerID: "w1", Status: protocol.StatusIdle}, nil)
		switch {
		case err != nil:
			sawReset = true
		case code == 500:
			saw500 = true
		default:
			t.Fatalf("dropped response delivered: %d", code)
		}
	}
	if !sawReset || !saw500 {
		t.Fatalf("expected both drop flavours (reset=%v 500=%v)", sawReset, saw500)
	}
	// Every dropped sync committed an assignment that the next sync found lost.
	j := e.job("j1")
	if j.State != JobAssigned || j.Assignments < 2 {
		t.Fatalf("drop must commit the assignment: %+v", j)
	}
	e.srv.ClearFaults()
	resp, _ := w.idle()
	if resp.AssignedJob == nil || resp.AssignedJob.JobID != "j1" {
		t.Fatalf("reconciliation should hand j1 out again: %+v", resp)
	}
	if e.srv.Snapshot().Counters.Requeues[ReasonLost] < 2 {
		t.Fatal("lost requeues not recorded")
	}
}

func TestFaultDropFinalizeThenRetryIsDuplicate(t *testing.T) {
	e := newEnv(t, Options{})
	e.enqueue("j1")
	w := e.client("w1")
	w.register()
	w.idle()
	w.running("j1")
	e.srv.SetFault(EndpointFinalize, Fault{DropResponseRate: 1})
	req := completed("/processed/j1/master.m3u8")
	req.WorkerID = "w1"
	if code, err := w.do("POST", protocol.FinalizePath("j1"), req, nil); err == nil && code == 200 {
		t.Fatal("response should have been dropped")
	}
	e.srv.ClearFaults()
	wantCode(t, "retry", w.finalize("j1", req), 200)
	st := e.srv.Snapshot()
	if st.Job("j1").State != JobCompleted || st.Counters.DuplicateFinalizes != 1 {
		t.Fatalf("state: %+v counters %+v", st.Job("j1"), st.Counters)
	}
}

func TestFaultLatency(t *testing.T) {
	e := newEnv(t, Options{})
	e.srv.SetFault(EndpointRegister, Fault{Latency: 150 * time.Millisecond})
	w := e.client("w1")
	start := time.Now()
	w.register()
	if d := time.Since(start); d < 150*time.Millisecond {
		t.Fatalf("latency not applied: %v", d)
	}
}

func TestFaultValidation(t *testing.T) {
	e := newEnv(t, Options{})
	for _, f := range []Fault{{ErrorRate: -0.1}, {ErrorRate: 0.7, DropResponseRate: 0.7}, {Latency: -1}} {
		if err := e.srv.SetFault(EndpointSync, f); err == nil {
			t.Fatalf("invalid fault accepted: %+v", f)
		}
	}
}

// The dashboard's JavaScript iterates these arrays: they must never be null.
func TestStateJSONHasNoNullArrays(t *testing.T) {
	e := newEnv(t, Options{})
	e.srv.Restart()
	_, body := adminDo(t, e, "GET", "/admin/state", "")
	for _, key := range []string{`"workers":null`, `"jobs":null`, `"violations":null`} {
		if strings.Contains(string(body), key) {
			t.Fatalf("state JSON contains %s: %s", key, body)
		}
	}
	w := e.client("w1")
	w.mustDo("POST", protocol.PathRegister, protocol.RegisterRequest{WorkerID: "w1"}, nil)
	_, body = adminDo(t, e, "GET", "/admin/state", "")
	if strings.Contains(string(body), `"capabilities":null`) {
		t.Fatalf("worker capabilities serialised as null: %s", body)
	}
}
