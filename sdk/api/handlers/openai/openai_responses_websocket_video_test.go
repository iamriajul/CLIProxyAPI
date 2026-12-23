package openai

import (
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
)

// Native client video calls must be merged, replaced and tracked like any
// other tool call, or the replayed history is duplicated or left unanswered.
func TestResponsesWebsocketTreatsVideoCallsAsToolCalls(t *testing.T) {
	const user = `{"type":"message","id":"msg_1","role":"user","content":[{"type":"input_text","text":"what happens?"}]}`
	pairs := map[string][2]string{
		"function": {`{"type":"function_call","call_id":"c1","name":"f","arguments":"{}"}`, `{"type":"function_call_output","call_id":"c1","output":"x"}`},
		"read":     {`{"type":"video_read_call","call_id":"c1","execution":"client","video_id":"v","start_seconds":0,"end_seconds":1,"modalities":["audio"]}`, `{"type":"video_read_call_output","call_id":"c1","execution":"client","output":"x"}`},
		"metadata": {`{"type":"video_metadata_call","call_id":"c1","execution":"client","video_id":"v"}`, `{"type":"video_metadata_call_output","call_id":"c1","execution":"client","output":"x"}`},
	}
	last := []byte(`{"model":"gpt-6.3-astra","stream":true,"input":[` + user + `]}`)
	for name, pair := range pairs {
		call, output := pair[0], pair[1]
		merge := func(input string) string {
			t.Helper()
			got, _, errMsg := normalizeResponsesWebsocketRequest([]byte(`{"type":"response.create","input":[`+input+`]}`), last, []byte(`[`+call+`]`))
			if errMsg != nil {
				t.Fatalf("%s: %v", name, errMsg.Error)
			}
			return ojson.GetBytes(got, "input").Raw
		}
		full := merge(user + "," + call + "," + output)
		if strings.Count(full, `"call_id":"c1"`) != 2 || strings.Count(full, "what happens?") != 1 {
			t.Errorf("%s: a full transcript was merged into the old one: %s", name, full)
		}
		next := merge(output)
		if ojson.Parse(next).Get("#").Int() != 3 || strings.Count(next, `"call_id":"c1"`) != 2 {
			t.Errorf("%s: an incremental output lost its call: %s", name, next)
		}

		pending := map[string]struct{}{}
		recordPendingToolCallIDsFromPayload(pending, []byte(`{"type":"response.output_item.done","item":`+call+`}`))
		if _, ok := pending["c1"]; !ok {
			t.Errorf("%s: call not tracked as pending", name)
		}
		if ids := []string{"c1"}; !inputSatisfiesPendingToolCalls(ojson.Parse(`[`+output+`]`), ids) || inputSatisfiesPendingToolCalls(ojson.Parse(`[]`), ids) {
			t.Errorf("%s: output does not answer its call", name)
		}
	}
	if isCompleteResponsesWebsocketToolCall(ojson.Parse(`{"type":"video_read_call","call_id":"c1","status":"in_progress"}`)) {
		t.Error("an announced read counts as complete")
	}
}
