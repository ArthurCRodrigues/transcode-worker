// Package e2e holds fast black-box end-to-end tests (build tag integration):
// they build the real transcode-worker binary, run it against the fake
// orchestrator with a NAS directory full of generated clips, and check the
// CLI contract and the published HLS output.
//
//	go test -tags integration ./test/e2e/...
//
// Requires ffmpeg and ffprobe on PATH (skipped otherwise, or failed when
// TRANSCODE_REQUIRE_FFMPEG=1).
package e2e
