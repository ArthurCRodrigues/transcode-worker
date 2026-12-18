package media

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"strconv"
	"time"
)

// probeInfo is what the pipeline needs to know about the source.
type probeInfo struct {
	Duration time.Duration // 0 when unknown
	// Width and Height are the displayed size of the main video stream,
	// i.e. after applying rotation metadata (ffmpeg autorotates by default).
	Width, Height int
	HasAudio      bool
	VideoCodec    string
	PixFmt        string
	// Interlaced is true for field-coded video (camcorder 1080i, DVB, DV).
	Interlaced bool
}

type ffprobeOutput struct {
	Streams []struct {
		CodecType   string `json:"codec_type"`
		CodecName   string `json:"codec_name"`
		Width       int    `json:"width"`
		Height      int    `json:"height"`
		PixFmt      string `json:"pix_fmt"`
		FieldOrder  string `json:"field_order"`
		Duration    string `json:"duration"`
		Disposition struct {
			AttachedPic int `json:"attached_pic"`
		} `json:"disposition"`
		Tags struct {
			Rotate string `json:"rotate"`
		} `json:"tags"`
		SideDataList []struct {
			Rotation *float64 `json:"rotation"`
		} `json:"side_data_list"`
	} `json:"streams"`
	Format struct {
		Duration string `json:"duration"`
	} `json:"format"`
}

// parseProbe interprets `ffprobe -print_format json -show_format -show_streams`.
// The main video stream is the first one that is not cover art, matching the
// [0:V:0] stream specifier used by the plan.
func parseProbe(data []byte) (*probeInfo, error) {
	var out ffprobeOutput
	if err := json.Unmarshal(data, &out); err != nil {
		return nil, fmt.Errorf("parse ffprobe output: %w", err)
	}
	info := &probeInfo{Duration: parseSeconds(out.Format.Duration)}
	foundVideo := false
	for _, s := range out.Streams {
		switch s.CodecType {
		case "audio":
			info.HasAudio = true
		case "video":
			if foundVideo || s.Disposition.AttachedPic == 1 {
				continue
			}
			foundVideo = true
			info.Width, info.Height = s.Width, s.Height
			info.VideoCodec, info.PixFmt = s.CodecName, s.PixFmt
			switch s.FieldOrder {
			case "tt", "bb", "tb", "bt":
				info.Interlaced = true
			}
			rot := 0.0
			if r, err := strconv.ParseFloat(s.Tags.Rotate, 64); err == nil {
				rot = r
			}
			for _, sd := range s.SideDataList {
				if sd.Rotation != nil {
					rot = *sd.Rotation
				}
			}
			if q := int(math.Round(math.Abs(rot))) % 180; q == 90 {
				info.Width, info.Height = info.Height, info.Width
			}
			if info.Duration == 0 {
				info.Duration = parseSeconds(s.Duration)
			}
		}
	}
	if !foundVideo {
		return nil, errNoVideo
	}
	return info, nil
}

var errNoVideo = errors.New("input has no video stream")

func parseSeconds(s string) time.Duration {
	f, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsNaN(f) || f <= 0 || f > 1e7 {
		return 0
	}
	return time.Duration(f * float64(time.Second))
}

// statTimeout bounds os.Stat on the input: a hard-mounted NFS share that has
// gone away blocks stat forever in the kernel. On timeout the goroutine is
// abandoned (it ends whenever the kernel gives up); it holds no resources
// beyond its stack.
func statTimeout(ctx context.Context, path string, d time.Duration) (fs.FileInfo, error) {
	type res struct {
		fi  fs.FileInfo
		err error
	}
	ch := make(chan res, 1)
	go func() {
		fi, err := os.Stat(path)
		ch <- res{fi, err}
	}()
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case r := <-ch:
		return r.fi, r.err
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-t.C:
		return nil, fmt.Errorf("stat %s: no answer after %v (NAS unreachable?)", path, d)
	}
}

// probe checks the input exists and runs ffprobe on it with a timeout.
// Missing input (or not a regular file) and inputs without video are job
// errors; anything else (NAS down, timeout, ffprobe crash) is retryable.
func (t *Transcoder) probe(ctx context.Context, path string) (*probeInfo, error) {
	fi, err := statTimeout(ctx, path, t.opts.ProbeTimeout)
	switch {
	case err != nil && ctx.Err() != nil:
		return nil, cancelled(ctx)
	case errors.Is(err, fs.ErrNotExist):
		return nil, &JobError{Retryable: false, Msg: "input file not found: " + path}
	case err != nil:
		return nil, &JobError{Retryable: true, Msg: "cannot access input", Err: err}
	case fi.IsDir():
		return nil, &JobError{Retryable: false, Msg: "input is a directory, not a file: " + path}
	}

	pctx, cancel := context.WithTimeout(ctx, t.opts.ProbeTimeout)
	defer cancel()
	args := []string{"-v", "error", "-print_format", "json", "-show_format", "-show_streams", path}
	out, tail, err := runCapture(pctx, t.opts.FFprobePath, args, t.opts.Priority, 4<<20)
	switch {
	case err != nil && ctx.Err() != nil:
		return nil, cancelled(ctx)
	case err != nil && pctx.Err() != nil:
		return nil, &JobError{Retryable: true, Msg: fmt.Sprintf("ffprobe timed out after %v (NAS slow or unreachable?)", t.opts.ProbeTimeout)}
	case err != nil:
		return nil, &JobError{Retryable: true, Msg: "ffprobe failed" + tailSuffix(tail), Err: err}
	}
	info, err := parseProbe(out)
	if errors.Is(err, errNoVideo) {
		return nil, &JobError{Retryable: false, Msg: errNoVideo.Error()}
	}
	if err != nil {
		return nil, &JobError{Retryable: true, Msg: "ffprobe returned unexpected output", Err: err}
	}
	return info, nil
}

// cancelled is the error returned when the caller's context ends a run.
func cancelled(ctx context.Context) error {
	return &JobError{Retryable: true, Msg: "transcode cancelled", Err: ctx.Err()}
}
