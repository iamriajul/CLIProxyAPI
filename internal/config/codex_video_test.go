package config

import "testing"

func TestCodexVideoLimits(t *testing.T) {
	parse := func(limits string) (*Config, error) {
		return ParseConfigBytes([]byte("config-version: 8\nmultimedia:\n  codex-video: true\n  codex-video-limits:\n" + limits))
	}
	cfg, err := parse("    max-file-mb: 48\n    max-reads: 8\n")
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.CodexVideoLimits.WithDefaults(); got != (CodexVideoLimits{MaxFileMB: 48, MaxCallerMB: 64, MaxTotalMB: 128, MaxReads: 8, MaxFramesPerRead: 12, MaxMediaMB: 16, Resolution: 360}) {
		t.Fatalf("limits = %+v", got)
	}
	for _, bad := range []string{
		"    max-file-mb: 65\n", // above the default per-caller limit
		"    max-file-mb: 513\n    max-caller-mb: 600\n    max-total-mb: 700\n",
		"    max-caller-mb: 200\n",
		"    max-reads: -1\n",
		"    resolution: 1080\n",
	} {
		if _, err = parse(bad); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}

func TestCodexAudioRejectionFallbackPath(t *testing.T) {
	cfg, err := ParseConfigBytes([]byte("config-version: 8\nupstream:\n  codex:\n    audio-rejection-fallback: true\n"))
	if err != nil || !cfg.Codex.AudioRejectionFallback {
		t.Fatalf("err=%v", err)
	}
}
