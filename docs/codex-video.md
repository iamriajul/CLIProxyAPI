# Experimental video reads with Codex OAuth

Enable `multimedia.codex-video: true` in a v8 configuration on a single CPA instance with authenticated clients and a locally registered ChatGPT Codex OAuth model. Keep it off unless you have permission to upload the recordings to the account selected by CPA. Use a dedicated OAuth pool: membership in a plan does not guarantee access to the Video Understanding app. This is not a general Files API or an MCP gateway.

There are two ways to read a video. **Hosted** reads (`execution: "server"`, most of this page) upload the MP4 and need the setting above. **Client** reads (`execution: "client"`) keep the file with the caller and need no setting; see [Client-executed reads](#client-executed-reads).

## Reproduce with a synthetic clip

Generate an MP4 **on the client**. The proxy does not invoke FFmpeg or the Codex CLI.

```sh
ffmpeg -f lavfi -i color=blue:s=320x240:d=2 -f lavfi -i color=yellow:s=320x240:d=2 \
  -f lavfi -i color=magenta:s=320x240:d=2 -f lavfi -i "aevalsrc='0.5*sin(2*PI*880*t)*lt(mod(t,2),0.3)':d=6" \
  -filter_complex '[0:v][1:v][2:v]concat=n=3:v=1:a=0[v]' -map '[v]' -map 3:a \
  -c:v libx264 -c:a aac control.mp4
```

Set `CPA_BASE_URL` to the CPA endpoint **including `/v1`** and `CPA_CLIENT_KEY` to a CPA client key. The example requires both variables so it cannot silently connect to another endpoint.

```python
import os
from pathlib import Path
from openai import OpenAI

client = OpenAI(base_url=os.environ["CPA_BASE_URL"], api_key=os.environ["CPA_CLIENT_KEY"], max_retries=0)
video = client.files.create(file=Path("control.mp4"), purpose="user_data")
try:
    response = client.responses.create(
        model="gpt-6.3-astra",
        tools=[{"type": "video_read", "execution": "server"}],
        input=[{"role": "user", "content": [
            {"type": "input_video_reference", "file_id": video.id, "execution": "server"},
            {"type": "input_text", "text": "Inspect seconds 0 to 6 at 2 fps. Name the colors in order, give transition times, and count the beeps."},
        ]}],
    )
    print(response.output_text)
finally:
    client.files.delete(video.id)
```

Expect blue, yellow and magenta, changing at 2 and 4 seconds, and three beeps. An HTTP 200 by itself does not establish what the model inspected: read `coverage` on each `video_read_call` in the response.

```json
{"type": "video_read_call", "status": "completed", "execution": "server", "start_seconds": 0, "end_seconds": 6,
 "modalities": ["frames", "audio"], "frames": {"fps": 2},
 "coverage": {"modalities": ["frames", "audio"], "frames_returned": 12, "frame_timestamps": [0, 0.5, 1], "truncated": false,
              "audio": {"status": "returned", "start_seconds": 0, "duration_seconds": 6},
              "source": {"duration_seconds": 6, "width": 320, "height": 240, "source_fps": 25, "has_audio": true}}}
```

The top-level `modalities` are what the model asked for; `coverage` is what it received (`coverage` is a CPA addition, and fields the service does not report are left out). `audio.status` is `returned`, `no_track` (the file has no sound), `not_returned` (sound was requested and none came back) or `rejected_by_model` (the account refused audio input, and the answer rests on frames alone). `truncated` means a limit cut the read short.

## Request lifecycle and limits

The limits below are defaults, set under `multimedia.codex-video-limits`:

| Setting | Default | Highest | Meaning |
|---|---|---|---|
| `max-file-mb` | 32 | 512 | One upload |
| `max-caller-mb` | 64 | | Stored per API key; at least `max-file-mb` |
| `max-total-mb` | 128 | | Stored for everyone, in memory; at least `max-caller-mb` |
| `max-reads` | 4 | 32 | Reads per request |
| `max-frames-per-read` | 12 | 120 | Frames per read |
| `max-media-mb` | 16 | 256 | Encoded frames and audio per request (audio needs about 4 MB per minute) |
| `resolution` | 360 | 720 | Short side of a normal frame, in pixels |

CPA refuses to load a configuration with contradictory limits. The three storage limits apply on restart, the others at once. For recordings of several minutes, raise `max-reads`, `max-frames-per-read` and `max-media-mb` together.

The local store also holds at most 1,024 files, for 15 minutes each. This is not a process-wide memory limit: active reads can retain their own references and decoded tool responses consume additional memory.

Each caller can stage up to `max-caller-mb` and 64 files. Both caller and shared limits count uploads in progress. A caller at its limit receives HTTP 429 (`video_storage_quota_exceeded`); a full shared store returns HTTP 503 (`video_storage_full`). Delete unused files to release reservations for completed uploads.

Only direct Codex OAuth credentials are eligible. A router cannot substitute a plugin executor or another provider. The proxy checks the final inference headers before uploading and on every subsequent turn. Do not override the selected account, bearer token or host. If upstream rejects file creation with 401 or 429 before any video bytes have been sent, normal credential refresh and failover apply. Once the upload starts, a failed read must not resubmit the recording to another account. A new client request is a separate operation.

- `POST /v1/files` stages MP4 bytes in memory, scoped to the authenticated principal and provider. The file ID works only on that instance. Configure sticky routing if needed. Deleting or expiring an ID prevents new lookups, not already running requests.
- The selected OAuth account receives the video only after the first inference request passes validation. Payload rules apply to each inference turn. Removing the video function or dropping or replacing video frames or audio fails the request instead of producing a text-only answer.
- Reusing a local file ID in another request performs a new upload and may select another account. `DELETE /v1/files/{file_id}` removes only the local copy. It does **not** erase data already sent to OpenAI.
- CPA translates one server-side video tool into model-directed function calls. The selected account handles the upload, `video_understanding.video_view` reads and inference for a request. Frames and audio are supplied to subsequent turns. The returned usage totals include all inference turns; tool output is not a byte-for-byte replica of hosted OpenAI events.
- The model chooses frames, the original audio, or both for each window, and can ask for sharper 720-pixel frames to read small text. Audio is offered only when the model catalog lists audio input (`gpt-6.3-astra` does). If the account refuses audio anyway, CPA keeps the frames, tells the model it could not listen and records `rejected_by_model`.
- A window the service or the limits refuse is reported to the model, which can ask for another one. The request fails if no read succeeds.
- With `"stream": true` the answer arrives as Responses stream events once the reads are finished. It is not streamed token by token.
- One video and user text per request, over HTTP. No arbitrary URLs, local paths, previous-response chaining, additional tools or client-specified tool choice.
- The upstream services are account-dependent and may change. A failed upload, unavailable tool or empty read is an error, not permission to answer without video evidence. A tool failure can occur **after** uploading the video. Do not enable this feature on a shared instance without reviewing caller identity, account routing, retention and logging policies.

## Client-executed reads

A client that decodes its own video sends `{"type": "video_read", "execution": "client"}` and answers the model's `video_read_call` and `video_metadata_call` items itself, as in OpenAI's [client-side example](https://github.com/openai/openai-python/tree/main/examples/responses/client_side_video_understanding). This works on ChatGPT Codex OAuth accounts over HTTP, streaming and WebSocket, whether or not `codex-video` is enabled. CPA uploads, stores and decodes nothing.

The ChatGPT Codex backend rejects the native tool type, so CPA sends two functions in its place, `cliproxy_video_read` and `cliproxy_video_metadata`, and turns their calls back into native items. Do not define functions with these names. In a stream, the arguments still arrive as `response.function_call_arguments` events; take the finished call from `response.output_item.done`. API-key and Sign in with ChatGPT upstreams receive the native items unchanged.

## Audio the account refuses

An account can answer "Audio input is not supported by this model" even for a model that lists audio. Codex replays the whole conversation on every turn, so one refused clip then breaks every later turn. `upstream.codex.audio-rejection-fallback: true` retries such a request once with the audio of **earlier** turns replaced by a short note. Audio in the newest input (the last user message, or the latest tool results) is never dropped, so that request still fails and says why. Sending another message is enough to continue. Follow-up turns on a socket with `response-steering` are not covered. To try the other accounts first, add an `oauth.request-scoped-errors` rule with `action: continue` for the message.
