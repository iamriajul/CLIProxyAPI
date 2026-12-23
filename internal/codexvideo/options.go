package codexvideo

import (
	"errors"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"

	"github.com/MoeForge/moego/ojson"
)

const (
	// DefaultMaxReads bounds the reads of one request.
	DefaultMaxReads = 4
	// DefaultMaxMediaBytes bounds the encoded frames and audio of one request.
	DefaultMaxMediaBytes = 16 << 20
	// highResolution is the largest short side video_view accepts.
	highResolution = 720
	// mediaURLSlack covers data URL prefixes, which the reader does not count.
	mediaURLSlack = 64 << 10
)

// Options are the limits of one hosted request. Zero values mean defaults.
type Options struct {
	MaxReads      int
	MaxFrames     int
	MaxMediaBytes int
	Resolution    int
	// Audio offers the soundtrack. Set it only for models that accept audio.
	Audio bool
}

func (o Options) withDefaults() Options {
	if o.MaxReads <= 0 {
		o.MaxReads = DefaultMaxReads
	}
	if o.MaxFrames <= 0 {
		o.MaxFrames = maxFrames
	}
	if o.MaxMediaBytes <= 0 {
		o.MaxMediaBytes = DefaultMaxMediaBytes
	}
	if o.Resolution <= 0 {
		o.Resolution = viewResolution
	}
	return o
}

// reader is the function the model calls for one window.
func (o Options) reader() string {
	what := "frames only"
	properties := `"start":{"type":"number"},"end":{"type":"number"},"fps":{"type":"number","description":"Frames sampled per second, 0.01 to 60. Ignored for audio alone."},"high_resolution":{"type":"boolean","description":"Sharper frames, for small text or fine detail. Prefer few frames."}`
	required := `"start","end","fps","high_resolution"`
	if o.Audio {
		what = "frames, the original audio, or both"
		properties += `,"include":{"type":"string","enum":["frames","audio","frames_and_audio"],"description":"Include audio whenever speech, music or any sound matters to the question."}`
		required += `,"include"`
	}
	description := fmt.Sprintf("Inspect the attached video in seconds [start,end): %s. Start at 0; the first result states the total duration. At most %d frames per call, so choose fps for the window, and %d calls total. Use sparse overview windows first on long videos.", what, o.MaxFrames, o.MaxReads)
	return `[{"type":"function","name":"video_read","description":` + strconv.Quote(description) + `,"strict":true,"parameters":{"type":"object","properties":{` + properties + `},"required":[` + required + `],"additionalProperties":false}}]`
}

func (o Options) request(args ojson.Result, start, end, fps float64) ReadRequest {
	req := ReadRequest{Start: start, End: end, FPS: fps, Resolution: o.Resolution, Frames: true, MaxFrames: o.MaxFrames}
	if args.Get("high_resolution").Bool() {
		req.Resolution = highResolution
	}
	if o.Audio {
		include := args.Get("include").String()
		req.Audio = include == "audio" || include == "frames_and_audio"
		req.Frames = include != "audio"
	}
	if !req.Frames && !(req.FPS >= 0.01 && req.FPS <= 60) {
		req.FPS = 1
	}
	return req
}

// refusal explains a window that must not be sent upstream, or returns "".
func (r ReadRequest) refusal() string {
	switch {
	case !(r.Start >= 0 && r.Start < r.End && r.End <= 36000):
		return "Not read: use 0 <= start < end."
	case !(r.FPS >= 0.01 && r.FPS <= 60):
		return "Not read: use an fps between 0.01 and 60."
	case r.Frames && math.Ceil((r.End-r.Start)*r.FPS) > float64(r.MaxFrames):
		return fmt.Sprintf("Not read: this window would need more than %d frames. Lower fps or shorten the window.", r.MaxFrames)
	case r.MaxBytes <= 0:
		return "Not read: the media limit of this request is used up. Answer from what you have."
	}
	return ""
}

func (r ReadRequest) item(callID string, media Media) map[string]any {
	modalities := make([]string, 0, 2)
	item := map[string]any{"type": "video_read_call", "id": "vrc_" + callID, "call_id": callID, "status": "completed", "execution": "server", "start_seconds": r.Start, "end_seconds": r.End, "coverage": media.coverage(r)}
	if r.Frames {
		modalities = append(modalities, "frames")
		item["frames"] = map[string]any{"fps": r.FPS}
	}
	if r.Audio {
		modalities = append(modalities, "audio")
	}
	item["modalities"] = modalities
	return item
}

// AudioRejected recognizes the refusal the Codex backend sends for audio
// input, which it can return even for a model that advertises audio.
func AudioRejected(err error) bool {
	status, ok := errors.AsType[interface {
		error
		StatusCode() int
	}](err)
	if !ok || status.StatusCode() != http.StatusBadRequest {
		return false
	}
	text := err.Error()
	return strings.Contains(text, "Audio input is not supported") || strings.Contains(text, "Audio input is not available")
}

// dropAudio replaces the soundtrack in doc with a note the model can act on.
func (t *Turn) dropAudio(doc *ojson.Doc) error {
	for i, item := range doc.Get("input").Array() {
		for j, part := range item.Get("content").Array() {
			if part.Get("type").String() != "input_audio" {
				continue
			}
			if err := doc.Set(fmt.Sprintf("input.%d.content.%d", i, j), map[string]string{"type": "input_text", "text": "[Audio omitted: this account cannot receive it. Do not describe any sound, and say that the audio could not be heard.]"}); err != nil {
				return err
			}
		}
	}
	t.audio = nil
	return nil
}

func rejectCoverageAudio(read map[string]any) {
	coverage, _ := read["coverage"].(map[string]any)
	if audio, ok := coverage["audio"].(map[string]any); ok && audio["status"] == "returned" {
		coverage["audio"] = map[string]any{"status": "rejected_by_model"}
		coverage["modalities"] = []string{}
		if coverage["frames_returned"] != 0 {
			coverage["modalities"] = []string{"frames"}
		}
	}
}
