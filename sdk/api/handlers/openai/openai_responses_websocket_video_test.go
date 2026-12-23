package openai

import (
	"strings"
	"testing"
	"time"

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

// A hosted read is finished when it arrives. Waiting for an output would
// replace the conversation with the next message alone.
func TestResponsesWebsocketHostedVideoCallNeedsNoOutput(t *testing.T) {
	const hosted = `{"type":"video_read_call","id":"vrc_1","call_id":"c1","status":"completed","execution":"server","file_id":"file-1","start_seconds":0,"end_seconds":1,"modalities":["frames"]}`
	pending := map[string]struct{}{}
	recordPendingToolCallIDsFromPayload(pending, []byte(`{"type":"response.completed","response":{"output":[`+hosted+`]}}`))
	if len(pending) != 0 {
		t.Fatalf("hosted call is pending: %v", pending)
	}
	item, err := parseResponsesWebsocketInputItem([]byte(hosted))
	if err != nil {
		t.Fatal(err)
	}
	client, err := parseResponsesWebsocketInputItem([]byte(strings.Replace(strings.Replace(hosted, "server", "client", 1), `"c1"`, `"c2"`, 1)))
	if err != nil {
		t.Fatal(err)
	}
	cache := newWebsocketToolOutputCache(time.Minute, 10)
	kept, err := repairResponsesToolCallItems(cache, cache, "s", []responsesWebsocketInputItem{item, client}, false, false, nil, true)
	if err != nil || len(kept) != 1 || kept[0].callID != "c1" {
		t.Fatalf("kept=%v err=%v; want the hosted call and not the unanswered client call", kept, err)
	}
	output := responseCompletedOutputFromPayload([]byte(`{"type":"response.completed","response":{"output":[]}}`), map[int64][]byte{0: []byte(hosted)}, nil)
	if !strings.Contains(string(output), "vrc_1") {
		t.Fatalf("hosted call dropped from the output: %s", output)
	}
}
