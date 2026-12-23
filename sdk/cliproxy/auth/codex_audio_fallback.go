package auth

import (
	"context"
	"slices"
	"strconv"
	"strings"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/codexvideo"
	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	log "github.com/sirupsen/logrus"
)

const codexAudioOmitted = "[Audio omitted: the upstream refused audio input. Its content is unknown.]"

type codexAudioFallbackKey struct{}

// codexStreamRefusal carries a refusal that ExecuteStream delivers as the only
// chunk of a stream instead of returning it.
type codexStreamRefusal struct{ err error }

func noteCodexStreamRefusal(ctx context.Context, err error) {
	if refusal, ok := ctx.Value(codexAudioFallbackKey{}).(*codexStreamRefusal); ok {
		refusal.err = err
	}
}

// withCodexAudioFallback runs an execution and, when every eligible Codex
// credential refused audio input, repeats it once without the audio of earlier
// turns. Otherwise one refused clip would fail every later turn of the thread.
func withCodexAudioFallback[T any](ctx context.Context, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, run func(context.Context, cliproxyexecutor.Request, cliproxyexecutor.Options) (T, error), discard func(T)) (T, error) {
	refusal := &codexStreamRefusal{}
	ctx = context.WithValue(ctx, codexAudioFallbackKey{}, refusal)
	result, err := run(ctx, req, opts)
	inStream := err == nil && refusal.err != nil
	cause := err
	if inStream {
		cause = refusal.err
	}
	if cause == nil || ctx.Err() != nil || !codexvideo.AudioRejected(cause) {
		return result, err
	}
	payload, changed := omitEarlierAudio(req.Payload)
	if !changed {
		return result, err
	}
	if inStream && discard != nil {
		discard(result)
	}
	req.Payload = payload
	if len(opts.OriginalRequest) > 0 {
		opts.OriginalRequest, _ = omitEarlierAudio(opts.OriginalRequest)
	}
	log.WithField("model", req.Model).Warn("codex refused audio input; retrying without the audio of earlier turns")
	return run(ctx, req, opts)
}

func (m *Manager) codexAudioFallbackEnabled(ctx context.Context, providers []string) bool {
	if m == nil || ctx.Value(codexAudioFallbackKey{}) != nil || !slices.Contains(providers, "codex") {
		return false
	}
	cfg, _ := m.runtimeConfig.Load().(*internalconfig.Config)
	return cfg != nil && cfg.Codex.AudioRejectionFallback
}

// omitEarlierAudio replaces the audio of all but the newest input with a note.
// The newest input is the last user message or the last group of tool outputs,
// with any developer messages after it. Dropping audio there would answer a
// question the model never heard. Protecting everything since the last model
// output instead would keep a refused clip for ever: a refused turn has none.
func omitEarlierAudio(body []byte) ([]byte, bool) {
	doc := ojson.NewDoc(body)
	const audio = "input_audio"
	list, text := "input", "input_text"
	if doc.Get("messages").IsArray() {
		list, text = "messages", "text"
	}
	items := doc.Get(list).Array()
	newest := len(items) - 1
	for newest > 0 && (items[newest].Get("role").String() == "developer" || items[newest].Get("role").String() == "system") {
		newest--
	}
	for newest > 0 && isToolOutput(items[newest]) && isToolOutput(items[newest-1]) {
		newest--
	}
	changed := false
	for i := 0; i < newest; i++ {
		if items[i].Get("type").String() == "video_read_call_output" && items[i].Get("output.audio.audio_url").Exists() {
			path := list + "." + strconv.Itoa(i) + ".output.audio"
			if doc.Set(path, map[string]string{codexvideo.OmittedAudioField: codexAudioOmitted}) == nil {
				changed = true
			}
			continue
		}
		if !strings.Contains(items[i].Raw, audio) {
			continue
		}
		for _, field := range []string{"content", "output"} {
			for j, part := range items[i].Get(field).Array() {
				if part.Get("type").String() != audio {
					continue
				}
				path := list + "." + strconv.Itoa(i) + "." + field + "." + strconv.Itoa(j)
				if doc.Set(path, map[string]string{"type": text, "text": codexAudioOmitted}) == nil {
					changed = true
				}
			}
		}
	}
	if !changed {
		return body, false
	}
	return doc.Bytes(), true
}

func isToolOutput(item ojson.Result) bool {
	return strings.HasSuffix(item.Get("type").String(), "_call_output") || item.Get("role").String() == "tool"
}
