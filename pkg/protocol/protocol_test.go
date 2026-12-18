package protocol

import (
	"encoding/json"
	"testing"
)

func TestValidateJobID(t *testing.T) {
	good := []string{"job-1", "a", "Job_2.retry-3", "1767791635", "console", "nullable", "com10"}
	bad := []string{"", "CON", "nul", "nul.json", "Com1", "lpt9.x", "../etc", "..", ".hidden", "a/b", `a\b`, "a b", "C:", "-rf", string(make([]byte, 200))}
	for _, id := range good {
		if err := ValidateJobID(id); err != nil {
			t.Errorf("%q should be valid: %v", id, err)
		}
	}
	for _, id := range bad {
		if err := ValidateJobID(id); err == nil {
			t.Errorf("%q should be invalid", id)
		}
	}
}

func TestPathsEscape(t *testing.T) {
	if got := FinalizePath("a/b"); got != "/api/v1/jobs/a%2Fb/finalize" {
		t.Fatalf("got %s", got)
	}
}

// TestLegacyJobDecodes guards backward compatibility with the job shape documented in the original README.
func TestLegacyJobDecodes(t *testing.T) {
	raw := `{"ack":true,"assigned_job":{"job_id":"job-1767791635","movie_id":"movie-456",
	  "input":{"source_url":"movies/sample_3840x2160.mkv","format":"mkv"},
	  "outputs":[{"resolution":"720p","bitrate":"2500k","codec":"h264_nvenc","dest_path":"processed/sample/720p/"}],
	  "hls_settings":{"master_playlist_name":"index.m3u8","segment_time":6}}}`
	var r SyncResponse
	if err := json.Unmarshal([]byte(raw), &r); err != nil {
		t.Fatal(err)
	}
	j := r.AssignedJob
	if j == nil || j.JobID != "job-1767791635" || j.Input.SourceURL != "movies/sample_3840x2160.mkv" || len(j.Outputs) != 1 {
		t.Fatalf("bad decode: %+v", j)
	}
	if j.SegmentTimeOrDefault() != 6 || j.AudioCodecFor(&j.Outputs[0]) != "aac" || j.AudioChannelsOrDefault() != 2 {
		t.Fatal("defaults wrong")
	}
}
