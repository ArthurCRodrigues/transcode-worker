package discovery

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// TestLookupRealAvahi resolves a service published through the local
// avahi-daemon over real multicast. Opt-in (TRANSCODE_TEST_AVAHI=1) because it
// needs avahi-daemon and avahi-publish, and multicast is unreliable in CI.
func TestLookupRealAvahi(t *testing.T) {
	if os.Getenv("TRANSCODE_TEST_AVAHI") != "1" {
		t.Skip("set TRANSCODE_TEST_AVAHI=1 to run against the local avahi-daemon")
	}
	bin, err := exec.LookPath("avahi-publish")
	if err != nil {
		t.Skip("avahi-publish not installed")
	}
	port := 20000 + os.Getpid()%10000
	name := fmt.Sprintf("transcode-worker test %d", os.Getpid())
	cmd := exec.Command(bin, "-s", name, ServiceType, fmt.Sprint(port), "path=/itest", "scheme=http")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })
	time.Sleep(time.Second) // let avahi probe and announce the name

	// Another orchestrator may exist on this LAN; retry until ours shows up.
	want := fmt.Sprintf(":%d/itest", port)
	deadline := time.Now().Add(10 * time.Second)
	for {
		u, err := Lookup(context.Background(), 3*time.Second)
		t.Logf("Lookup: %q %v", u, err)
		if err == nil && strings.HasSuffix(u, want) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("service published by avahi not found (last: %q %v)", u, err)
		}
	}
}
