package codexvideo

import (
	"bytes"
	"fmt"
	"strconv"
	"strings"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
)

// Client-executed video_read: the caller decodes its own file and the model
// only asks for intervals. The ChatGPT Codex backend rejects the native tool
// type, so these items travel as two functions instead. Their names are
// reserved to the proxy, which lets every transport restore a response from
// the payload alone, with no per-request or per-connection state.
const (
	clientToolPrefix   = "cliproxy_video_"
	clientReadTool     = clientToolPrefix + "read"
	clientMetadataTool = clientToolPrefix + "metadata"

	clientReadDefinition = `{"type":"function","name":"` + clientReadTool + `","description":"Read an interval [start_seconds, end_seconds) of a video attached by video_id. Returns timestamped frames, the original audio, or both. Start with a sparse overview, then read short intervals at a higher frame rate. Request audio whenever speech, music or sound matters.","strict":false,"parameters":{"type":"object","properties":{"video_id":{"type":"string"},"start_seconds":{"type":"number","minimum":0},"end_seconds":{"type":"number","description":"Exclusive end. Must be greater than start_seconds."},"modalities":{"type":"array","minItems":1,"items":{"type":"string","enum":["frames","audio"]}},"frames":{"type":"object","description":"Required when modalities contains frames. Omit otherwise.","properties":{"fps":{"type":"number","description":"Frames sampled per second. Must be positive."},"size":{"type":"object","description":"Output size in pixels.","properties":{"width":{"type":"integer"},"height":{"type":"integer"}},"required":["width","height"],"additionalProperties":false},"crop":{"type":"object","description":"Source rectangle in display pixels, applied before resizing.","properties":{"x":{"type":"integer"},"y":{"type":"integer"},"width":{"type":"integer"},"height":{"type":"integer"}},"required":["x","y","width","height"],"additionalProperties":false}},"required":["fps"],"additionalProperties":false}},"required":["video_id","start_seconds","end_seconds","modalities"],"additionalProperties":false}}`

	clientMetadataDefinition = `{"type":"function","name":"` + clientMetadataTool + `","description":"Get the duration, display size, frame rate and audio track presence of a video attached by video_id.","strict":false,"parameters":{"type":"object","properties":{"video_id":{"type":"string"}},"required":["video_id"],"additionalProperties":false}}`

	// OmittedAudioField replaces audio_url in a client read whose audio the
	// upstream refused. It holds the note the model gets instead.
	OmittedAudioField = "omitted"

	nativeClientTool = `{"type":"video_read","execution":"client"}`
)

// ClientExecuted reports whether body uses video_read only in client mode, so
// the hosted path must leave it alone. Mixed requests stay with Reference,
// which rejects them.
func ClientExecuted(body []byte) bool {
	if !bytes.Contains(body, []byte("video_")) {
		return false
	}
	root := ojson.ParseBytes(body)
	client, hosted := false, false
	note := func(execution string) {
		if execution == "client" {
			client = true
		} else {
			hosted = true
		}
	}
	for _, tool := range root.Get("tools").Array() {
		if tool.Get("type").String() == "video_read" {
			note(tool.Get("execution").String())
		}
	}
	for _, item := range root.Get("input").Array() {
		for _, part := range item.Get("content").Array() {
			if part.Get("type").String() == "input_video_reference" {
				note(part.Get("execution").String())
			}
		}
	}
	return client && !hosted
}

// BridgeClientRequest rewrites client-executed video items for the ChatGPT
// Codex backend and reports whether doc changed. Hosted items are untouched.
// items are doc's input items when the caller already has them, or nil.
func BridgeClientRequest(doc *ojson.Doc, items []ojson.Result) bool {
	if doc == nil || doc.Len() == 0 {
		return false
	}
	edits := map[string]string{}
	tools := doc.Get("tools")
	if strings.Contains(tools.Raw, "video_read") {
		added := false
		for i, tool := range tools.Array() {
			if tool.Get("type").String() == "video_read" && tool.Get("execution").String() == "client" {
				edits["tools."+strconv.Itoa(i)] = clientReadDefinition
				added = true
			}
		}
		if added {
			edits["tools.-1"] = clientMetadataDefinition
		}
	}
	choice := doc.Get("tool_choice")
	if len(edits) > 0 && choice.IsObject() {
		const function = `{"type":"function","name":"` + clientReadTool + `"}`
		if choice.Get("type").String() == "video_read" {
			edits["tool_choice"] = function
		}
		for i, tool := range choice.Get("tools").Array() {
			if tool.Get("type").String() == "video_read" {
				edits["tool_choice.tools."+strconv.Itoa(i)] = function
			}
		}
	}
	if items == nil {
		if input := doc.Get("input"); input.IsArray() && strings.Contains(input.Raw, "video_") {
			items = input.Array()
		}
	}
	for i, item := range items {
		if !strings.Contains(item.Raw, "video_") {
			continue
		}
		path := "input." + strconv.Itoa(i)
		if raw := bridgeClientItem(item); raw != "" {
			edits[path] = raw
			continue
		}
		for j, part := range item.Get("content").Array() {
			if part.Get("type").String() == "input_video_reference" && part.Get("execution").String() == "client" {
				edits[path+".content."+strconv.Itoa(j)] = marshal(map[string]string{
					"type": "input_text",
					"text": fmt.Sprintf("[Attached video, video_id: %q. Inspect it with %s before answering questions about it.]", part.Get("video_id").String(), clientReadTool),
				})
			}
		}
	}
	for path, raw := range edits {
		if err := doc.SetRaw(path, raw); err != nil {
			// The upstream reports the untranslated item; nothing is lost silently.
			delete(edits, path)
		}
	}
	return len(edits) > 0
}

// bridgeClientItem returns the backend form of one history item, or "".
func bridgeClientItem(item ojson.Result) string {
	kind := item.Get("type").String()
	if !strings.HasPrefix(kind, "video_") || item.Get("execution").String() == "server" {
		return ""
	}
	callID := item.Get("call_id").String()
	call := func(name string, fields ...string) string {
		args := ojson.NewDocString(`{}`)
		for _, field := range fields {
			if value := item.Get(field); value.Exists() && value.Type != ojson.Null {
				_ = args.SetRaw(field, value.Raw)
			}
		}
		return marshal(map[string]string{"type": "function_call", "call_id": callID, "name": name, "arguments": args.String()})
	}
	result := item.Get("output")
	text := result.String()
	switch kind {
	case "video_metadata_call":
		return call(clientMetadataTool, "video_id")
	case "video_read_call":
		return call(clientReadTool, "video_id", "start_seconds", "end_seconds", "modalities", "frames")
	case "video_metadata_call_output":
		if result.Type != ojson.String {
			text = result.Raw
		}
	case "video_read_call_output":
		if result.IsObject() {
			if parts := clientMediaParts(result); len(parts) > 0 {
				return marshal(map[string]any{"type": "function_call_output", "call_id": callID, "output": parts})
			}
			text = "The read returned no frames and no audio."
		}
	default:
		return ""
	}
	return marshal(map[string]string{"type": "function_call_output", "call_id": callID, "output": text})
}

func clientMediaParts(media ojson.Result) []map[string]string {
	var parts []map[string]string
	for _, frame := range media.Get("frames").Array() {
		parts = append(parts,
			map[string]string{"type": "input_text", "text": "Frame at " + seconds(frame.Get("timestamp_seconds").Float())},
			map[string]string{"type": "input_image", "image_url": frame.Get("image_url").String()})
	}
	if audio := media.Get("audio"); audio.Get("audio_url").String() != "" {
		parts = append(parts,
			map[string]string{"type": "input_text", "text": "Audio starting at " + seconds(audio.Get("start_seconds").Float())},
			map[string]string{"type": "input_audio", "audio_url": audio.Get("audio_url").String()})
	} else if note := audio.Get(OmittedAudioField).String(); note != "" {
		parts = append(parts, map[string]string{"type": "input_text", "text": note})
	}
	return parts
}

// RestoreClientResponse turns bridged calls in one response payload or stream
// event back into native client-executed items.
func RestoreClientResponse(payload []byte) []byte {
	if !bytes.Contains(payload, []byte(clientToolPrefix)) || !ojson.ValidBytes(payload) {
		return payload
	}
	doc := ojson.NewDoc(payload)
	changed := false
	set := func(path, raw string) {
		if raw != "" && doc.SetRaw(path, raw) == nil {
			changed = true
		}
	}
	set("item", restoreClientItem(doc.Get("item")))
	for _, root := range []string{"", "response."} {
		if doc.Get(root+"tool_choice.name").String() == clientReadTool {
			set(root+"tool_choice", `{"type":"video_read"}`)
		}
		for i, tool := range doc.Get(root + "tool_choice.tools").Array() {
			if tool.Get("name").String() == clientReadTool {
				set(root+"tool_choice.tools."+strconv.Itoa(i), `{"type":"video_read"}`)
			}
		}
		for i, item := range doc.Get(root + "output").Array() {
			set(root+"output."+strconv.Itoa(i), restoreClientItem(item))
		}
		tools := doc.Get(root + "tools")
		if !strings.Contains(tools.Raw, clientToolPrefix) {
			continue
		}
		native := make([]json.RawMessage, 0, 4)
		for _, tool := range tools.Array() {
			switch tool.Get("name").String() {
			case clientReadTool:
				native = append(native, json.RawMessage(nativeClientTool))
			case clientMetadataTool:
			default:
				native = append(native, json.RawMessage(tool.Raw))
			}
		}
		set(root+"tools", marshal(native))
	}
	if !changed {
		return payload
	}
	return doc.Bytes()
}

func restoreClientItem(item ojson.Result) string {
	if item.Get("type").String() != "function_call" {
		return ""
	}
	name := item.Get("name").String()
	if name != clientReadTool && name != clientMetadataTool {
		return ""
	}
	out := map[string]any{"id": item.Get("id").String(), "call_id": item.Get("call_id").String(), "execution": "client"}
	// Arguments are still empty when the item is announced.
	args := ojson.Result{}
	if raw := item.Get("arguments").String(); ojson.Valid(raw) {
		args = ojson.Parse(raw)
	}
	if id := args.Get("video_id"); id.Type == ojson.String {
		out["video_id"] = id.String()
	}
	if name == clientMetadataTool {
		out["type"] = "video_metadata_call"
		return marshal(out)
	}
	out["type"] = "video_read_call"
	out["status"] = "completed"
	if status := item.Get("status").String(); status != "" {
		out["status"] = status
	}
	if !args.IsObject() {
		return marshal(out)
	}
	for _, field := range []string{"start_seconds", "end_seconds"} {
		if value := args.Get(field); value.Type == ojson.Number {
			out[field] = json.RawMessage(value.Raw)
		}
	}
	modalities := make([]string, 0, 2)
	for _, value := range args.Get("modalities").Array() {
		if mode := value.String(); mode == "frames" || mode == "audio" {
			modalities = append(modalities, mode)
		}
	}
	if len(modalities) == 0 {
		modalities = append(modalities, "frames")
	}
	out["modalities"] = modalities
	// The native item carries frame options exactly when frames are requested.
	if strings.Contains(strings.Join(modalities, ","), "frames") {
		out["frames"] = map[string]int{"fps": 1}
		if frames := args.Get("frames"); frames.Get("fps").Type == ojson.Number {
			out["frames"] = json.RawMessage(frames.Raw)
		}
	}
	return marshal(out)
}

func seconds(value float64) string {
	return strconv.FormatFloat(value, 'f', -1, 64) + " s"
}

// marshal encodes maps and slices of plain values, which cannot fail.
func marshal(value any) string {
	raw, err := json.Marshal(value)
	if err != nil {
		return ""
	}
	return string(raw)
}
