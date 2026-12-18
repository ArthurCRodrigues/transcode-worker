//go:build chaos

package chaos

import (
	"flag"
	"fmt"
	"hash/fnv"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/ArthurCRodrigues/transcode-worker/internal/testutil"
	"github.com/ArthurCRodrigues/transcode-worker/test/internal/harness"
)

var (
	flagSeed      = flag.Uint64("chaos.seed", 0, "master seed (0 = derive from the clock; always printed)")
	flagDuration  = flag.Duration("chaos.duration", 90*time.Second, "fault-injection window per experiment")
	flagWorkers   = flag.Int("chaos.workers", 3, "worker processes per experiment")
	flagRecovery  = flag.Duration("chaos.recovery", 2*time.Minute, "deadline for all jobs to finish after faults stop")
	flagRSSLimit  = flag.Int("chaos.rss-limit-mb", 100, "max worker RSS (MB); x10 with -chaos.race")
	flagRace      = flag.Bool("chaos.race", false, "build the worker with -race and fail on any data race")
	flagArtifacts = flag.String("chaos.artifacts", "", "copy logs, state and reports of every experiment here")
	flagReport    = flag.String("chaos.report", "", "append the text reports to this file")
)

var (
	masterSeed uint64
	runRoot    string // everything for this run lives here
	workerBin  string
	shimBin    string
	realFFmpeg string

	clipsOnce sync.Once
	clipsDir  string
	clips     []harness.Clip
	clipsOK   bool
)

func TestMain(m *testing.M) {
	flag.Parse()
	if reason := harness.RequireFFmpegMain(); reason != "" {
		fmt.Println("skipping chaos tests:", reason)
		os.Exit(0)
	}
	masterSeed = *flagSeed
	if masterSeed == 0 {
		masterSeed = uint64(time.Now().UnixNano()) & (1<<53 - 1)
	}
	fmt.Printf("chaos: master seed %d (reproduce with -chaos.seed=%d), fault window %s per experiment, %d workers\n",
		masterSeed, masterSeed, *flagDuration, *flagWorkers)

	var err error
	if runRoot, err = os.MkdirTemp("", fmt.Sprintf("transcode-chaos-%d-", masterSeed)); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	if realFFmpeg, err = exec.LookPath("ffmpeg"); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	bin := filepath.Join(runRoot, "bin")
	if workerBin, err = harness.BuildWorker(bin, *flagRace); err == nil {
		shimBin = filepath.Join(bin, "chaosffmpeg"+harness.ExeSuffix())
		err = harness.Build(harness.Module+"/test/chaos/chaosffmpeg", shimBin, false)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	code := m.Run()
	if code == 0 && *flagArtifacts == "" {
		os.RemoveAll(runRoot)
	} else {
		fmt.Println("chaos: run directory kept:", runRoot)
	}
	os.Exit(code)
}

// sampleClips generates the NAS template once: short clips, some with audio,
// one with a subtitle track (the classic HLS muxer trap).
func sampleClips(t *testing.T) (string, []harness.Clip) {
	t.Helper()
	clipsOnce.Do(func() {
		clipsDir = filepath.Join(runRoot, "clips")
		clips = harness.GenerateClips(t, clipsDir,
			testutil.ClipOptions{Name: "a.mkv", Seconds: 3, Audio: true},
			testutil.ClipOptions{Name: "b.mkv", Seconds: 2, Audio: true, Subtitles: true},
			testutil.ClipOptions{Name: "c.mp4", Seconds: 4},
			testutil.ClipOptions{Name: "d.mkv", Seconds: 4, Width: 480, Height: 360, Audio: true},
		)
		clipsOK = true
	})
	if !clipsOK {
		t.Fatal("clip generation failed earlier")
	}
	return clipsDir, clips
}

// deriveSeed gives every experiment (and every injector within it) its own
// reproducible stream.
func deriveSeed(seed uint64, name string) uint64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte(name))
	z := seed ^ h.Sum64()
	// splitmix64 finaliser
	z = (z ^ (z >> 30)) * 0xbf58476d1ce4e5b9
	z = (z ^ (z >> 27)) * 0x94d049bb133111eb
	return z ^ (z >> 31)
}
