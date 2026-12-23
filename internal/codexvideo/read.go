package codexvideo

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/MoeForge/moego/base64"
	"github.com/MoeForge/moego/ojson"
	"github.com/google/uuid"
)

// maxReadPages bounds how many cursor pages one read may follow.
const maxReadPages = 16

const tooMuchMedia = "The media for this window exceeds the size limit. Read a shorter window or a lower frame rate."

// ReadRequest is one window of video_view.
type ReadRequest struct {
	Start, End, FPS float64
	Resolution      int
	Frames, Audio   bool
	MaxFrames       int
	MaxBytes        int
}

// Media is what the service actually returned for a window.
type Media struct {
	Frames     []string  // image data URLs in order
	Timestamps []float64 // one per frame, or empty when the service gave none
	Audio      []string  // audio data URLs in order
	Truncated  bool      // more media exists than was kept
	Source     Source
}

// Source describes the whole video, when the service reported it.
type Source struct {
	Duration      float64
	Width, Height int64
	FPS           float64
	HasAudio      *bool
}

// MediaViewer is a Viewer that can also return audio, timestamps and further
// pages. Run uses it when available.
type MediaViewer interface {
	Viewer
	Read(context.Context, string, ReadRequest) (Media, error)
}

// windowError is a refusal of this window only. The model may ask for another.
type windowError struct{ reason string }

func (e windowError) Error() string { return e.reason }

// Read returns the requested modalities of one window, following cursors until
// the window is complete or a limit is reached.
func (r Remote) Read(ctx context.Context, ref string, req ReadRequest) (Media, error) {
	var media Media
	if err := r.checkAuth(); err != nil {
		return media, err
	}
	if !strings.HasPrefix(ref, fileURIPrefix) || !validFileID(strings.TrimPrefix(ref, fileURIPrefix)) {
		return media, errors.New("codexvideo: source ref must be sediment://file_<id>")
	}
	modalities := make([]string, 0, 2)
	if req.Frames {
		modalities = append(modalities, "frames")
	}
	if req.Audio {
		modalities = append(modalities, "audio")
	}
	session := &mcpSession{remote: r, client: r.httpClient()}
	defer session.close(ctx)
	if err := session.initialize(ctx); err != nil {
		return media, err
	}
	cursor, size := "", 0
	for page := 1; ; page++ {
		call := ojson.NewDocString(`{"jsonrpc":"2.0","method":"tools/call","params":{}}`)
		if err := setAll(call,
			"id", page,
			"params.name", videoViewTool,
			"params._meta._codex_apps.resource_uri", videoViewResourceURI,
			"params._meta._codex_apps.contains_mcp_source", true,
			"params._meta._codex_apps.call_id", "call_"+uuid.NewString(),
			"params.arguments.source_ref", ref,
			"params.arguments.start", req.Start,
			"params.arguments.end", req.End,
			"params.arguments.fps", req.FPS,
			"params.arguments.resolution", req.Resolution,
			"params.arguments.modalities", modalities,
		); err != nil {
			return media, err
		}
		if cursor != "" {
			if err := setAll(call, "params.arguments.cursor", cursor); err != nil {
				return media, err
			}
		}
		result, err := session.request(ctx, call.Bytes(), strconv.Itoa(page))
		if errors.Is(err, errResponseTooLarge) || errors.Is(err, bufio.ErrTooLong) {
			return Media{Source: media.Source}, windowError{tooMuchMedia}
		}
		if err != nil {
			return media, err
		}
		next, added, err := media.addPage(ojson.ParseBytes(result), req)
		if err != nil {
			return media, err
		}
		if size += added; size > req.MaxBytes {
			return Media{Source: media.Source}, windowError{tooMuchMedia}
		}
		if next == "" {
			break
		}
		framesDone := !req.Frames || len(media.Frames) >= req.MaxFrames
		audioDone := !req.Audio || (media.Source.HasAudio != nil && !*media.Source.HasAudio) || (req.Frames && len(media.Audio) > 0)
		if next == cursor || page == maxReadPages || (framesDone && audioDone) {
			media.Truncated = true
			break
		}
		cursor = next
	}
	if len(media.Frames) == 0 && len(media.Audio) == 0 {
		return media, windowError{"No media was returned for this window. Check that it lies inside the video."}
	}
	return media, nil
}

// addPage appends one video_view result. The first text block is a JSON header
// describing the source and the next cursor; "Frame at <n>s" labels precede
// their images.
func (m *Media) addPage(result ojson.Result, req ReadRequest) (next string, size int, err error) {
	if result.Get("isError").Bool() {
		return "", 0, windowError{"The video service could not read this window. Check that it lies inside the video."}
	}
	header, label := false, -1.0
	for _, block := range result.Get("content").Array() {
		switch block.Get("type").String() {
		case "text":
			text := strings.TrimSpace(block.Get("text").String())
			if !header && strings.HasPrefix(text, "{") && ojson.Valid(text) {
				header = true
				next = m.Source.parse(ojson.Parse(text))
			} else if at, ok := frameLabel(text); ok {
				label = at
			}
		case "image":
			mime, data := block.Get("mimeType").String(), block.Get("data").String()
			if !validImageMIME(mime) || !validBase64(data) {
				return "", 0, errors.New("codexvideo: video_view returned an invalid image")
			}
			if len(m.Frames) >= req.MaxFrames {
				m.Truncated, label = true, -1
				continue
			}
			if label >= 0 && len(m.Timestamps) == len(m.Frames) {
				m.Timestamps = append(m.Timestamps, label)
			}
			label = -1
			m.Frames = append(m.Frames, "data:"+mime+";base64,"+data)
			size += len(data)
		case "audio":
			if !req.Audio {
				continue
			}
			mime, data := audioMIME(block.Get("mimeType").String()), block.Get("data").String()
			if mime == "" {
				continue // reported as not returned
			}
			if !validBase64(data) {
				return "", 0, errors.New("codexvideo: video_view returned an invalid audio clip")
			}
			clip := "data:" + mime + ";base64," + data
			if slices.Contains(m.Audio, clip) {
				continue // a page may repeat the clip of the whole window
			}
			m.Audio = append(m.Audio, clip)
			size += len(data)
		}
	}
	// A partly labelled window would attach times to the wrong frames.
	if len(m.Timestamps) != len(m.Frames) {
		m.Timestamps = nil
	}
	return next, size, nil
}

func (s *Source) parse(header ojson.Result) (next string) {
	if v := header.Get("duration_seconds").Float(); v > 0 {
		s.Duration = v
	} else if v = header.Get("video_duration_seconds").Float(); v > 0 {
		s.Duration = v
	}
	if v := header.Get("width").Int(); v > 0 {
		s.Width = v
	}
	if v := header.Get("height").Int(); v > 0 {
		s.Height = v
	}
	if v := header.Get("source_fps").Float(); v > 0 {
		s.FPS = v
	}
	if v := header.Get("has_audio"); v.IsBool() {
		has := v.Bool()
		s.HasAudio = &has
	}
	return header.Get("next_cursor").String()
}

func frameLabel(text string) (float64, bool) {
	rest, ok := strings.CutPrefix(text, "Frame at ")
	if !ok {
		return 0, false
	}
	number, _, _ := strings.Cut(rest, " ")
	at, err := strconv.ParseFloat(strings.TrimRight(number, "s.:,"), 64)
	return at, err == nil && at >= 0
}

func validBase64(data string) bool {
	if data == "" {
		return false
	}
	_, err := base64.StdEncoding.ValidateString(data)
	return err == nil
}

// audioMIME returns the type the Responses API accepts, or "" when it would
// refuse the clip.
func audioMIME(mime string) string {
	switch strings.ToLower(strings.TrimSpace(mime)) {
	case "audio/wav", "audio/x-wav", "audio/wave", "audio/vnd.wave":
		return "audio/wav"
	case "audio/mpeg", "audio/mp3":
		return "audio/mpeg"
	case "audio/mp4", "audio/m4a", "audio/x-m4a":
		return "audio/mp4"
	case "audio/webm":
		return "audio/webm"
	case "audio/ogg":
		return "audio/ogg"
	}
	return ""
}

// wavSeconds returns the duration of a canonical PCM WAV data URL, or 0 when
// the header does not state it.
func wavSeconds(url string) float64 {
	data, ok := strings.CutPrefix(url, "data:audio/wav;base64,")
	if !ok || len(data) < 60 {
		return 0
	}
	head, err := base64.StdEncoding.DecodeString(data[:60])
	if err != nil || len(head) < 44 || string(head[:4]) != "RIFF" || string(head[36:40]) != "data" {
		return 0
	}
	rate := binary.LittleEndian.Uint32(head[28:32])
	if rate == 0 {
		return 0
	}
	payload := len(data)/4*3 - strings.Count(data[len(data)-2:], "=") - 44
	return float64(payload) / float64(rate)
}

func (m Media) describe(req ReadRequest) string {
	var out strings.Builder
	if req.Frames {
		fmt.Fprintf(&out, "%d frames follow in order for [%g, %g) seconds at %g fps.", len(m.Frames), req.Start, req.End, req.FPS)
		if len(m.Timestamps) > 0 {
			out.WriteString(" Frame times in seconds: ")
			for i, at := range m.Timestamps {
				if i > 0 {
					out.WriteString(", ")
				}
				out.WriteString(strconv.FormatFloat(at, 'f', -1, 64))
			}
			out.WriteString(".")
		}
	}
	if req.Audio {
		switch m.audioStatus() {
		case "returned":
			fmt.Fprintf(&out, " The original audio of this window follows, starting at %g seconds.", req.Start)
		case "no_track":
			out.WriteString(" This video has no audio track.")
		default:
			out.WriteString(" No audio was returned for this window. Do not describe its sound.")
		}
	}
	if m.Truncated {
		out.WriteString(" This read was cut short by a limit. Read the remaining part in a shorter window.")
	}
	if m.Source.Duration > 0 {
		fmt.Fprintf(&out, " The whole video lasts %g seconds.", m.Source.Duration)
	}
	return strings.TrimSpace(out.String())
}

func (m Media) audioStatus() string {
	switch {
	case len(m.Audio) > 0:
		return "returned"
	case m.Source.HasAudio != nil && !*m.Source.HasAudio:
		return "no_track"
	default:
		return "not_returned"
	}
}

// coverage reports what the model received, without any media bytes.
func (m Media) coverage(req ReadRequest) map[string]any {
	returned := make([]string, 0, 2)
	out := map[string]any{"frames_returned": len(m.Frames), "truncated": m.Truncated}
	if len(m.Frames) > 0 {
		returned = append(returned, "frames")
	}
	if len(m.Timestamps) > 0 {
		out["frame_timestamps"] = m.Timestamps
	}
	if req.Audio {
		audio := map[string]any{"status": m.audioStatus()}
		if len(m.Audio) > 0 {
			returned = append(returned, "audio")
			audio["start_seconds"] = req.Start
			total := 0.0
			for _, clip := range m.Audio {
				length := wavSeconds(clip)
				if length == 0 {
					total = 0
					break
				}
				total += length
			}
			if total > 0 {
				audio["duration_seconds"] = total
			}
		}
		out["audio"] = audio
	}
	out["modalities"] = returned
	source := map[string]any{}
	if m.Source.Duration > 0 {
		source["duration_seconds"] = m.Source.Duration
	}
	if m.Source.Width > 0 && m.Source.Height > 0 {
		source["width"], source["height"] = m.Source.Width, m.Source.Height
	}
	if m.Source.FPS > 0 {
		source["source_fps"] = m.Source.FPS
	}
	if m.Source.HasAudio != nil {
		source["has_audio"] = *m.Source.HasAudio
	}
	if len(source) > 0 {
		out["source"] = source
	}
	return out
}
