package codexvideo

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/MoeForge/moego/base64"
	"github.com/MoeForge/moego/ojson"
)

func wavData(samples int) string {
	head := []byte("RIFF\x00\x00\x00\x00WAVEfmt \x10\x00\x00\x00\x01\x00\x01\x00\xc0\x5d\x00\x00\x80\xbb\x00\x00\x02\x00\x10\x00data")
	head = binary.LittleEndian.AppendUint32(head, uint32(2*samples))
	return base64.StdEncoding.EncodeToString(append(head, make([]byte, 2*samples)...))
}

func viewPages(t *testing.T, pages ...string) (*fakeTransport, func() []recordedRequest) {
	transport := &fakeTransport{}
	served := 0
	transport.handle = mcpHandler(t, func() *http.Response {
		served++
		return response(200, "application/json", fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"result":%s}`, served, pages[served-1]))
	})
	return transport, func() (calls []recordedRequest) {
		for _, req := range transport.all() {
			if ojson.Get(req.Body, "method").String() == "tools/call" {
				calls = append(calls, req)
			}
		}
		return calls
	}
}

const image = `{"type":"image","mimeType":"image/jpeg","data":"YQ=="}`

func label(at string) string { return `{"type":"text","text":"Frame at ` + at + `s"}` }

func TestReadFollowsPagesAndKeepsTimes(t *testing.T) {
	transport, calls := viewPages(t,
		`{"content":[{"type":"text","text":"{\"duration_seconds\":13,\"width\":320,\"height\":240,\"source_fps\":25,\"has_audio\":true,\"next_cursor\":\"p2\"}"},`+label("0.000")+`,`+image+`]}`,
		`{"content":[{"type":"text","text":"{\"duration_seconds\":13,\"has_audio\":true,\"next_cursor\":null}"},`+label("12.5")+`,`+image+`,{"type":"text","text":"Audio 0-13s"},{"type":"audio","mimeType":"audio/x-wav","data":"`+wavData(24000)+`"}]}`)
	req := ReadRequest{End: 13, FPS: 1, Resolution: 360, Frames: true, Audio: true, MaxFrames: 12, MaxBytes: 1 << 20}
	got, err := newRemote(transport).Read(t.Context(), "sediment://file_abc", req)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Frames) != 2 || fmt.Sprint(got.Timestamps) != "[0 12.5]" || len(got.Audio) != 1 || !strings.HasPrefix(got.Audio[0], "data:audio/wav;base64,") || got.Truncated || got.Source.Duration != 13 {
		t.Fatalf("media = %+v", got)
	}
	sent := calls()
	if len(sent) != 2 {
		t.Fatalf("calls = %d", len(sent))
	}
	args := `{"source_ref":"sediment://file_abc","start":0,"end":13,"fps":1,"resolution":360,"modalities":["frames","audio"]`
	assertJSONEqual(t, "first page", ojson.Get(sent[0].Body, "params.arguments").Raw, args+`}`)
	assertJSONEqual(t, "second page", ojson.Get(sent[1].Body, "params.arguments").Raw, args+`,"cursor":"p2"}`)
	cover := ojson.Parse(marshal(got.coverage(req)))
	if cover.Get("audio.duration_seconds").Float() != 1 || cover.Get("audio.status").String() != "returned" || cover.Get("source.has_audio").Raw != "true" || strings.Contains(cover.Raw, "base64") {
		t.Fatalf("coverage = %s", cover.Raw)
	}
}

func TestReadKeepsARepeatedClipOnce(t *testing.T) {
	page := func(next, data string) string {
		return `{"content":[{"type":"text","text":"{\"next_cursor\":\"` + next + `\"}"},{"type":"audio","mimeType":"audio/wav","data":"` + data + `"}]}`
	}
	transport, _ := viewPages(t, page("2", "YQ=="), page("3", "YQ=="), page("", "Yg=="))
	got, err := newRemote(transport).Read(t.Context(), "sediment://file_abc", ReadRequest{End: 3, FPS: 1, Resolution: 360, Audio: true, MaxBytes: 8})
	if err != nil || strings.Join(got.Audio, " ") != "data:audio/wav;base64,YQ== data:audio/wav;base64,Yg==" {
		t.Fatalf("audio=%v err=%v", got.Audio, err)
	}
}

func TestReadReportsWhatIsMissing(t *testing.T) {
	header := func(fields string) string {
		return `{"type":"text","text":"{` + strings.ReplaceAll(fields, `"`, `\"`) + `}"}`
	}
	req := ReadRequest{End: 3, FPS: 1, Resolution: 360, Frames: true, Audio: true, MaxFrames: 2, MaxBytes: 1 << 20}
	for name, tc := range map[string]struct {
		page, status string
		truncated    bool
	}{
		"no track":          {header(`"has_audio":false`) + `,` + image, "no_track", false},
		"audio left out":    {header(`"has_audio":true`) + `,` + image, "not_returned", false},
		"unplayable format": {header(`"has_audio":true`) + `,` + image + `,{"type":"audio","mimeType":"audio/flac","data":"YQ=="}`, "not_returned", false},
		"too many frames":   {header(`"has_audio":false`) + `,` + image + `,` + image + `,` + image, "no_track", true},
	} {
		t.Run(name, func(t *testing.T) {
			transport, _ := viewPages(t, `{"content":[`+tc.page+`]}`)
			got, err := newRemote(transport).Read(t.Context(), "sediment://file_abc", req)
			if err != nil || got.audioStatus() != tc.status || got.Truncated != tc.truncated || len(got.Audio) != 0 {
				t.Fatalf("media=%+v err=%v", got, err)
			}
		})
	}
}

func TestReadBoundsAndRefusals(t *testing.T) {
	page := `{"content":[{"type":"text","text":"{\"next_cursor\":\"same\"}"},` + image + `]}`
	refused := func(err error) bool { _, ok := errors.AsType[windowError](err); return ok }
	run := func(req ReadRequest, pages ...string) (Media, error, int) {
		transport, calls := viewPages(t, pages...)
		got, err := newRemote(transport).Read(t.Context(), "sediment://file_abc", req)
		return got, err, len(calls())
	}
	base := ReadRequest{End: 3, FPS: 1, Resolution: 360, Frames: true, MaxFrames: 12, MaxBytes: 1 << 20}
	if got, err, calls := run(base, page, page); err != nil || !got.Truncated || calls != 2 {
		t.Fatalf("a repeated cursor must stop the read: %v calls=%d", err, calls)
	}
	small := base
	small.MaxBytes = 2
	if _, err, _ := run(small, page); !refused(err) {
		t.Fatalf("oversized read: %v", err)
	}
	if _, err, _ := run(base, `{"isError":true,"content":[{"type":"text","text":"secret detail"}]}`); !refused(err) || strings.Contains(err.Error(), "secret") {
		t.Fatalf("tool error: %v", err)
	}
	huge := `{"content":[{"type":"audio","mimeType":"audio/wav","data":"` + strings.Repeat("A", maxMCPResponseBytes) + `"}]}`
	if _, err, _ := run(base, huge); !refused(err) {
		t.Fatalf("a response above the transport limit must be refused, not fatal: %.200v", err)
	}
	if _, err, _ := run(base, `{"content":[]}`); !refused(err) {
		t.Fatalf("empty window: %v", err)
	}
	if _, err, _ := run(base, `{"content":[{"type":"image","mimeType":"image/png","data":"@@"}]}`); err == nil || refused(err) {
		t.Fatalf("corrupt media must fail the request: %v", err)
	}
}

type mediaViewer struct {
	fakeViewer
	reads []ReadRequest
	next  func(ReadRequest) (Media, error)
}

func (v *mediaViewer) Read(_ context.Context, _ string, req ReadRequest) (Media, error) {
	v.reads = append(v.reads, req)
	return v.next(req)
}

func callFor(args string) string {
	return strings.Replace(callBody, `{\"start\":0,\"end\":6,\"fps\":2}`, strings.ReplaceAll(args, `"`, `\"`), 1)
}

func runMedia(t *testing.T, v Viewer, options Options, infer func(round int, body ojson.Result) (string, error)) ([]byte, error) {
	t.Helper()
	ctx, round := WithFile(t.Context(), "file-control", []byte("control")), 0
	return Run(ctx, []byte(requestBody), v, func(payload []byte, turn *Turn) ([]byte, error) {
		if err := turn.Prepare(ctx, ojson.NewDoc(payload)); err != nil {
			return nil, err
		}
		round++
		out, err := infer(round, ojson.ParseBytes(payload))
		return []byte(out), err
	}, options)
}

const frameURL, clipURL = "data:image/jpeg;base64,YQ==", "data:audio/wav;base64,Yg=="

func both(ReadRequest) (Media, error) {
	return Media{Frames: []string{frameURL}, Timestamps: []float64{1.5}, Audio: []string{clipURL}, Source: Source{Duration: 9}}, nil
}

func TestVideoAudioReachesTheModel(t *testing.T) {
	v := &mediaViewer{next: both}
	out, err := runMedia(t, v, Options{Audio: true, Resolution: 480}, func(round int, body ojson.Result) (string, error) {
		if round == 1 {
			if !strings.Contains(body.Get("tools.0.parameters.properties.include.enum").Raw, "audio") {
				t.Fatalf("audio not offered: %s", body.Get("tools").Raw)
			}
			return callFor(`{"start":0,"end":6,"fps":2,"high_resolution":true,"include":"frames_and_audio"}`), nil
		}
		note, media := body.Get("input.2.output").String(), body.Get("input.3")
		if !strings.Contains(note, "1.5") || !strings.Contains(note, "9 seconds") || media.Get("content.0.image_url").String() != frameURL || media.Get("content.1.audio_url").String() != clipURL {
			t.Fatalf("model received %s", body.Raw)
		}
		return answerBody, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(v.reads) != 1 || !v.reads[0].Audio || !v.reads[0].Frames || v.reads[0].Resolution != highResolution {
		t.Fatalf("reads = %+v", v.reads)
	}
	r := ojson.ParseBytes(out)
	if r.Get("output.0.modalities").Raw != `["frames","audio"]` || r.Get("output.0.coverage.audio.status").String() != "returned" || r.Get("output.0.coverage.frame_timestamps").Raw != "[1.5]" || strings.Contains(string(out), "base64") {
		t.Fatal(string(out))
	}
}

func TestVideoAudioIsNotOfferedToDeafModels(t *testing.T) {
	v := &mediaViewer{next: both}
	_, err := runMedia(t, v, Options{}, func(round int, body ojson.Result) (string, error) {
		if strings.Contains(body.Get("tools").Raw, "audio\"") {
			t.Fatal("audio offered")
		}
		if round == 1 {
			return callFor(`{"start":0,"end":6,"fps":2,"include":"audio"}`), nil
		}
		return answerBody, nil
	})
	if err != nil || v.reads[0].Audio || !v.reads[0].Frames {
		t.Fatalf("reads=%+v err=%v", v.reads, err)
	}
}

type statusError struct {
	code int
	text string
}

func (e statusError) Error() string   { return e.text }
func (e statusError) StatusCode() int { return e.code }

var errDeaf = statusError{400, `{"error":{"message":"Audio input is not supported by this model."}}`}

func TestVideoSurvivesRejectedAudio(t *testing.T) {
	v := &mediaViewer{next: both}
	out, err := runMedia(t, v, Options{Audio: true}, func(round int, body ojson.Result) (string, error) {
		switch round {
		case 1:
			return callFor(`{"start":0,"end":6,"fps":2,"include":"frames_and_audio"}`), nil
		case 2:
			return "", errDeaf
		}
		if strings.Contains(body.Raw, "input_audio") || !strings.Contains(body.Raw, frameURL) || !strings.Contains(body.Raw, "Audio omitted") {
			t.Fatalf("retry sent %s", body.Raw)
		}
		return answerBody, nil
	})
	if err != nil || v.uploads != 1 || len(v.reads) != 1 {
		t.Fatalf("uploads=%d reads=%d err=%v", v.uploads, len(v.reads), err)
	}
	if cover := ojson.GetBytes(out, "output.0.coverage"); cover.Get("audio.status").String() != "rejected_by_model" || cover.Get("modalities").Raw != `["frames"]` {
		t.Fatalf("coverage = %s", cover.Raw)
	}
}

// With only sound read and that sound refused, any answer would be invented.
func TestVideoRejectedAudioAloneIsNotAnAnswer(t *testing.T) {
	forced := false
	defer func() {
		if !forced {
			t.Error("the model was not made to look at the video")
		}
	}()
	v := &mediaViewer{next: func(ReadRequest) (Media, error) { return Media{Audio: []string{clipURL}}, nil }}
	_, err := runMedia(t, v, Options{Audio: true}, func(round int, body ojson.Result) (string, error) {
		switch round {
		case 1:
			return callFor(`{"start":0,"end":6,"fps":2,"include":"audio"}`), nil
		case 2:
			return "", errDeaf
		}
		forced = body.Get("tool_choice.name").String() == "video_read"
		return answerBody, nil
	})
	if err == nil {
		t.Fatal("answered without any evidence")
	}
}

func TestVideoRefusedWindowCanBeCorrected(t *testing.T) {
	v := &mediaViewer{next: func(req ReadRequest) (Media, error) {
		if req.Start >= 9 {
			return Media{}, windowError{"outside"}
		}
		return both(req)
	}}
	out, err := runMedia(t, v, Options{}, func(round int, body ojson.Result) (string, error) {
		switch round {
		case 1: // 60 frames: refused locally, without an upstream read
			return callFor(`{"start":0,"end":6,"fps":10}`), nil
		case 2:
			if !strings.Contains(body.Get("input.2.output").String(), "more than 12 frames") || body.Get("tool_choice.name").String() != "video_read" {
				t.Fatal(body.Raw)
			}
			return callFor(`{"start":9,"end":10,"fps":1}`), nil
		case 3:
			return callFor(`{"start":0,"end":6,"fps":2}`), nil
		}
		return answerBody, nil
	})
	if err != nil || len(v.reads) != 2 || ojson.GetBytes(out, "output.#").Int() != 2 {
		t.Fatalf("reads=%d err=%v out=%s", len(v.reads), err, out)
	}
	_, err = runMedia(t, v, Options{}, func(round int, _ ojson.Result) (string, error) {
		if round == 1 {
			return callFor(`{"start":9,"end":10,"fps":1}`), nil
		}
		return answerBody, nil
	})
	if err == nil {
		t.Fatal("answered although every read was refused")
	}
}

func TestVideoConfiguredReadLimit(t *testing.T) {
	for _, limit := range []int{0, 6} {
		v := &mediaViewer{next: both}
		_, err := runMedia(t, v, Options{MaxReads: limit}, func(round int, _ ojson.Result) (string, error) {
			if round <= 5 {
				return callFor(`{"start":0,"end":6,"fps":2}`), nil
			}
			return answerBody, nil
		})
		if limit == 0 && (err == nil || len(v.reads) != 4) || limit == 6 && (err != nil || len(v.reads) != 5) {
			t.Fatalf("limit %d: reads=%d err=%v", limit, len(v.reads), err)
		}
	}
}

func TestVideoRejectsChangedAudio(t *testing.T) {
	turn := &Turn{viewer: new(fakeViewer), audio: []string{clipURL}}
	payload := func(content string) *ojson.Doc {
		return ojson.NewDocString(`{"model":"m","tools":[{"type":"function","name":"video_read"}],"input":[{"role":"user","content":[` + content + `]}]}`)
	}
	ctx := WithFile(t.Context(), "f", []byte("control"))
	if err := turn.Prepare(ctx, payload(`{"type":"input_audio","audio_url":"`+clipURL+`"}`)); err != nil {
		t.Fatal(err)
	}
	for _, content := range []string{``, `{"type":"input_audio","audio_url":"data:audio/wav;base64,WA=="}`} {
		if err := turn.Prepare(ctx, payload(content)); err == nil {
			t.Fatalf("accepted %s", content)
		}
	}
}

func TestStreamEvents(t *testing.T) {
	response := `{"id":"resp_1","status":"incomplete","output":[{"type":"video_read_call","id":"vrc_1"},{"type":"message","id":"msg_1","status":"completed","content":[{"type":"output_text","text":"line\nbreak","annotations":[]}]}],"usage":{"total_tokens":3}}`
	var kinds []string
	var last, delta ojson.Result
	for i, frame := range strings.Split(strings.TrimSpace(string(Stream([]byte(response)))), "\n\n") {
		event, data, ok := strings.Cut(frame, "\ndata: ")
		last = ojson.Parse(data)
		if !ok || strings.Contains(data, "\n") || "event: "+last.Get("type").String() != event || last.Get("sequence_number").Int() != int64(i) {
			t.Fatalf("bad frame %q", frame)
		}
		kinds = append(kinds, strings.TrimPrefix(last.Get("type").String(), "response."))
		if last.Get("delta").Exists() {
			delta = last
		}
	}
	want := "created in_progress output_item.added output_item.done output_item.added content_part.added output_text.delta output_text.done content_part.done output_item.done incomplete"
	if strings.Join(kinds, " ") != want || delta.Get("delta").String() != "line\nbreak" || delta.Get("item_id").String() != "msg_1" || delta.Get("output_index").Int() != 1 {
		t.Fatalf("%v", kinds)
	}
	assertJSONEqual(t, "final response", last.Get("response").Raw, response)
}
