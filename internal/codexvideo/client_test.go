package codexvideo

import (
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
)

const clientBody = `{"model":"gpt-6.3-astra","tools":[{"type":"function","name":"mine"},{"type":"video_read","execution":"client"}],"tool_choice":{"type":"video_read"},"input":[
{"type":"message","role":"user","content":[{"type":"input_text","text":"What happens?"},{"type":"input_video_reference","execution":"client","video_id":"vid_r_1"}]},
{"type":"video_metadata_call","id":"fc_0","call_id":"c0","execution":"client","video_id":"vid_r_1"},
{"type":"video_metadata_call_output","call_id":"c0","output":{"duration_seconds":3,"has_audio":true}},
{"type":"video_read_call","id":"fc_1","call_id":"c1","status":"completed","video_id":"vid_r_1","start_seconds":0,"end_seconds":3,"modalities":["frames","audio"],"frames":{"fps":1}},
{"type":"video_read_call_output","call_id":"c1","execution":"client","status":"completed","output":{"frames":[{"timestamp_seconds":0,"image_url":"data:image/jpeg;base64,YQ=="},{"timestamp_seconds":1.5,"image_url":"data:image/jpeg;base64,Yg=="}],"audio":{"start_seconds":0,"audio_url":"data:audio/wav;base64,Yw=="}}},
{"type":"video_read_call","call_id":"c2","video_id":"vid_r_1","start_seconds":9,"end_seconds":10,"modalities":["audio"]},
{"type":"video_read_call_output","call_id":"c2","output":"Choose a nonempty interval inside the video."}]}`

func TestClientRequestBridge(t *testing.T) {
	doc := ojson.NewDocString(clientBody)
	if !BridgeClientRequest(doc, nil) {
		t.Fatal("client items not bridged")
	}
	body := doc.String()
	for _, native := range []string{`"video_read"`, "input_video_reference", "video_read_call", "video_metadata_call", "fc_0", "fc_1"} {
		if strings.Contains(body, native) {
			t.Fatalf("backend would reject %s in %s", native, body)
		}
	}
	for path, want := range map[string]string{
		"tools.#":                    "3",
		"tools.0.name":               "mine",
		"tools.1.name":               clientReadTool,
		"tools.2.name":               clientMetadataTool,
		"tool_choice.name":           clientReadTool,
		"input.0.content.0.text":     "What happens?",
		"input.0.content.1.type":     "input_text",
		"input.1.type":               "function_call",
		"input.1.name":               clientMetadataTool,
		"input.1.arguments":          `{"video_id":"vid_r_1"}`,
		"input.2.output":             `{"duration_seconds":3,"has_audio":true}`,
		"input.3.call_id":            "c1",
		"input.4.type":               "function_call_output",
		"input.4.output.0.text":      "Frame at 0 s",
		"input.4.output.1.image_url": "data:image/jpeg;base64,YQ==",
		"input.4.output.2.text":      "Frame at 1.5 s",
		"input.4.output.5.type":      "input_audio",
		"input.4.output.5.audio_url": "data:audio/wav;base64,Yw==",
		"input.6.output":             "Choose a nonempty interval inside the video.",
	} {
		if got := doc.Get(path).String(); got != want {
			t.Errorf("%s = %q, want %q", path, got, want)
		}
	}
	if !strings.Contains(doc.Get("input.0.content.1.text").String(), "vid_r_1") {
		t.Error("the model cannot name the video")
	}
	if args := ojson.Parse(doc.Get("input.3.arguments").String()); args.Get("frames.fps").Int() != 1 || args.Get("modalities.1").String() != "audio" || args.Get("end_seconds").Int() != 3 {
		t.Errorf("arguments = %s", args.Raw)
	}
	if BridgeClientRequest(doc, nil) {
		t.Error("bridging twice changed the request again")
	}
}

func TestClientBridgeLeavesOtherRequestsAlone(t *testing.T) {
	for _, body := range []string{
		requestBody,
		`{"tools":[{"type":"function","name":"video_read"}],"input":"video_read"}`,
		`{"input":[{"type":"video_read_call","execution":"server","call_id":"c"}]}`,
		`{"input":[{"type":"function_call","name":"video_read","call_id":"c","arguments":"{}"}]}`,
	} {
		doc := ojson.NewDocString(body)
		if BridgeClientRequest(doc, nil) || doc.String() != body {
			t.Errorf("changed %s to %s", body, doc.String())
		}
	}
}

func TestClientExecuted(t *testing.T) {
	for body, want := range map[string]bool{
		clientBody:  true,
		requestBody: false,
		strings.Replace(requestBody, `"execution":"server"}]`, `"execution":"client"}]`, 1): false,
		`{"tools":[{"type":"function","name":"video_read"}]}`:                               false,
		`{"tools":[{"type":"video_read"}]}`:                                                 false,
	} {
		if got := ClientExecuted([]byte(body)); got != want {
			t.Errorf("ClientExecuted = %v for %s", got, body)
		}
	}
}

func TestClientResponseRestore(t *testing.T) {
	read := `{"id":"fc_1","type":"function_call","status":"completed","name":"` + clientReadTool + `","call_id":"c1","arguments":"{\"video_id\":\"v\",\"start_seconds\":0.5,\"end_seconds\":3,\"modalities\":[\"frames\",\"audio\"],\"frames\":{\"fps\":2}}"}`
	meta := `{"id":"fc_2","type":"function_call","status":"completed","name":"` + clientMetadataTool + `","call_id":"c2","arguments":"{\"video_id\":\"v\"}"}`
	mine := `{"id":"fc_3","type":"function_call","name":"video_read","call_id":"c3","arguments":"{}"}`
	wantRead := `{"call_id":"c1","end_seconds":3,"execution":"client","frames":{"fps":2},"id":"fc_1","modalities":["frames","audio"],"start_seconds":0.5,"status":"completed","type":"video_read_call","video_id":"v"}`
	wantMeta := `{"call_id":"c2","execution":"client","id":"fc_2","type":"video_metadata_call","video_id":"v"}`

	done := ojson.ParseBytes(RestoreClientResponse([]byte(`{"type":"response.output_item.done","item":` + read + `}`)))
	assertJSONEqual(t, "item", done.Get("item").Raw, wantRead)

	added := ojson.ParseBytes(RestoreClientResponse([]byte(`{"type":"response.output_item.added","item":{"id":"fc_1","type":"function_call","status":"in_progress","name":"` + clientReadTool + `","call_id":"c1","arguments":""}}`)))
	assertJSONEqual(t, "announced item", added.Get("item").Raw, `{"id":"fc_1","type":"video_read_call","status":"in_progress","call_id":"c1","execution":"client"}`)

	for _, root := range []string{"response", ""} {
		body := `{"tool_choice":{"type":"function","name":"` + clientReadTool + `"},"output":[` + read + `,` + meta + `,` + mine + `],"tools":[{"type":"function","name":"mine"},` + clientReadDefinition + `,` + clientMetadataDefinition + `]}`
		if root != "" {
			body = `{"type":"response.completed","response":` + body + `}`
		}
		got := ojson.ParseBytes(RestoreClientResponse([]byte(body)))
		if root != "" {
			got = got.Get(root)
		}
		assertJSONEqual(t, "output", got.Get("output").Raw, `[`+wantRead+`,`+wantMeta+`,`+mine+`]`)
		assertJSONEqual(t, "tool_choice", got.Get("tool_choice").Raw, `{"type":"video_read"}`)
		assertJSONEqual(t, "tools", got.Get("tools").Raw, `[{"type":"function","name":"mine"},`+nativeClientTool+`]`)
	}
	allowed := `{"tool_choice":{"type":"allowed_tools","tools":[{"type":"function","name":"mine"},{"type":"function","name":"` + clientReadTool + `"}]}}`
	assertJSONEqual(t, "allowed tools", string(RestoreClientResponse([]byte(allowed))), `{"tool_choice":{"type":"allowed_tools","tools":[{"type":"function","name":"mine"},{"type":"video_read"}]}}`)
	own := `{"item":` + mine + `}`
	if got := string(RestoreClientResponse([]byte(own))); got != own {
		t.Errorf("a caller's own function was changed: %s", got)
	}
}

// Clients reject a read whose frame options contradict its modalities.
func TestClientReadAlwaysHasConsistentFrameOptions(t *testing.T) {
	for args, want := range map[string]string{
		`{\"modalities\":[\"audio\"],\"frames\":{\"fps\":2}}`: "",
		`{\"modalities\":[\"frames\"]}`:                       `{"fps":1}`,
		`{\"frames\":{\"fps\":4}}`:                            `{"fps":4}`,
	} {
		item := `{"item":{"type":"function_call","name":"` + clientReadTool + `","call_id":"c","arguments":"` + args + `"}}`
		if got := ojson.GetBytes(RestoreClientResponse([]byte(item)), "item.frames").Raw; got != want {
			t.Errorf("%s: frames = %s, want %s", args, got, want)
		}
	}
}
