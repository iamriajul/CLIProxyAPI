package codexvideo

import (
	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
)

// Stream renders a finished hosted response as Responses stream events. The
// reads run before any answer exists, so there is no earlier text to forward.
func Stream(response []byte) []byte {
	root := ojson.ParseBytes(response)
	var out []byte
	sequence := 0
	emit := func(kind string, fields map[string]any) {
		fields["type"], fields["sequence_number"] = kind, sequence
		sequence++
		out = append(out, "event: "+kind+"\ndata: "+marshal(fields)+"\n\n"...)
	}
	pending := ojson.NewDoc(response)
	_ = pending.Set("status", "in_progress")
	_ = pending.SetRaw("output", "[]")
	for _, field := range []string{"usage", "completed_at"} {
		if pending.Get(field).Exists() {
			_ = pending.SetRaw(field, "null")
		}
	}
	started := json.RawMessage(pending.Bytes())
	emit("response.created", map[string]any{"response": started})
	emit("response.in_progress", map[string]any{"response": started})
	for index, item := range root.Get("output").Array() {
		id := item.Get("id").String()
		message := item.Get("type").String() == "message"
		opening := json.RawMessage(item.Raw)
		if message {
			doc := ojson.NewDocString(item.Raw)
			_ = doc.Set("status", "in_progress")
			_ = doc.SetRaw("content", "[]")
			opening = doc.Bytes()
		}
		emit("response.output_item.added", map[string]any{"output_index": index, "item": opening})
		if message {
			for at, part := range item.Get("content").Array() {
				where := func(fields map[string]any) map[string]any {
					fields["item_id"], fields["output_index"], fields["content_index"] = id, index, at
					return fields
				}
				kind, field := "output_text", "text"
				if part.Get("type").String() == "refusal" {
					kind, field = "refusal", "refusal"
				}
				empty := ojson.NewDocString(part.Raw)
				_ = empty.Set(field, "")
				if part.Get("annotations").Exists() {
					_ = empty.SetRaw("annotations", "[]")
				}
				emit("response.content_part.added", where(map[string]any{"part": json.RawMessage(empty.Bytes())}))
				text := part.Get(field).String()
				delta, done := where(map[string]any{"delta": text}), where(map[string]any{field: text})
				if kind == "output_text" {
					delta["logprobs"], done["logprobs"] = []any{}, []any{}
				}
				emit("response."+kind+".delta", delta)
				emit("response."+kind+".done", done)
				emit("response.content_part.done", where(map[string]any{"part": json.RawMessage(part.Raw)}))
			}
		}
		emit("response.output_item.done", map[string]any{"output_index": index, "item": json.RawMessage(item.Raw)})
	}
	last := "response.completed"
	if root.Get("status").String() == "incomplete" {
		last = "response.incomplete"
	}
	emit(last, map[string]any{"response": json.RawMessage(response)})
	return out
}

// StreamError renders a failure once a stream has already started.
func StreamError(chunk []byte) []byte {
	return []byte("event: " + ojson.GetBytes(chunk, "type").String() + "\ndata: " + string(chunk) + "\n\n")
}
