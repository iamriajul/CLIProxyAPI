package config

import "fmt"

// CodexVideoLimits bounds hosted Codex video reads. Zero keeps the default.
type CodexVideoLimits struct {
	// MaxFileMB is the largest single upload. Default 32, at most 512.
	MaxFileMB int `yaml:"max-file-mb,omitempty" json:"max-file-mb,omitempty"`
	// MaxCallerMB is the storage one API key can hold. Default 64.
	MaxCallerMB int `yaml:"max-caller-mb,omitempty" json:"max-caller-mb,omitempty"`
	// MaxTotalMB is the storage all callers share, in memory. Default 128.
	MaxTotalMB int `yaml:"max-total-mb,omitempty" json:"max-total-mb,omitempty"`
	// MaxReads is the number of reads per request. Default 4, at most 32.
	MaxReads int `yaml:"max-reads,omitempty" json:"max-reads,omitempty"`
	// MaxFramesPerRead is the number of frames per read. Default 12, at most 120.
	MaxFramesPerRead int `yaml:"max-frames-per-read,omitempty" json:"max-frames-per-read,omitempty"`
	// MaxMediaMB bounds the encoded frames and audio per request. Default 16, at most 256.
	MaxMediaMB int `yaml:"max-media-mb,omitempty" json:"max-media-mb,omitempty"`
	// Resolution is the short side of a normal frame in pixels. Default 360, at most 720.
	Resolution int `yaml:"resolution,omitempty" json:"resolution,omitempty"`
}

// WithDefaults replaces unset limits.
func (l CodexVideoLimits) WithDefaults() CodexVideoLimits {
	for _, field := range []struct {
		value    *int
		fallback int
	}{
		{&l.MaxFileMB, 32}, {&l.MaxCallerMB, 64}, {&l.MaxTotalMB, 128},
		{&l.MaxReads, 4}, {&l.MaxFramesPerRead, 12}, {&l.MaxMediaMB, 16}, {&l.Resolution, 360},
	} {
		if *field.value == 0 {
			*field.value = field.fallback
		}
	}
	return l
}

// Validate rejects limits the upstream refuses or that contradict each other.
func (l CodexVideoLimits) Validate() error {
	l = l.WithDefaults()
	for _, field := range []struct {
		name       string
		value, max int
	}{
		{"max-file-mb", l.MaxFileMB, 512}, {"max-caller-mb", l.MaxCallerMB, 1 << 20}, {"max-total-mb", l.MaxTotalMB, 1 << 20},
		{"max-reads", l.MaxReads, 32}, {"max-frames-per-read", l.MaxFramesPerRead, 120}, {"max-media-mb", l.MaxMediaMB, 256}, {"resolution", l.Resolution, 720},
	} {
		if field.value < 1 || field.value > field.max {
			return fmt.Errorf("multimedia.codex-video-limits.%s must be between 1 and %d", field.name, field.max)
		}
	}
	if l.MaxFileMB > l.MaxCallerMB || l.MaxCallerMB > l.MaxTotalMB {
		return fmt.Errorf("multimedia.codex-video-limits must satisfy max-file-mb (%d) <= max-caller-mb (%d) <= max-total-mb (%d)", l.MaxFileMB, l.MaxCallerMB, l.MaxTotalMB)
	}
	return nil
}
