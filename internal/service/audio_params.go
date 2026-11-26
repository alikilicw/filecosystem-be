package service

import (
	"fmt"
	"slices"

	"github.com/alikilicw/filecosystem-be/internal/contracts"
	"github.com/alikilicw/filecosystem-be/internal/domain"
)

// AudioEncodeChange is what an audio edit changes about how the result is
// written; a nil field keeps the parent's.
type AudioEncodeChange struct {
	Format     *string `json:"format"`
	Bitrate    *int    `json:"bitrate"`
	SampleRate *int    `json:"sample_rate"`
	Channels   *int    `json:"channels"`
}

// AudioEditInput is one audio operation: at most one step, and any change to
// how the result is written. At least one of them must be set.
type AudioEditInput struct {
	Step   *contracts.AudioStep
	Encode *AudioEncodeChange
}

// normalizeAudioStep checks a step against the version it is applied to,
// durationMs long, and keeps only the fields its op uses. A cut that starts
// at the very beginning or runs to the very end is the same as keeping the
// rest, and is stored as that: it is simpler for the worker and reads the
// same in the history.
func normalizeAudioStep(s contracts.AudioStep, durationMs int64) (contracts.AudioStep, error) {
	out := contracts.AudioStep{Op: s.Op}
	switch s.Op {
	case contracts.AudioTrim:
		mode := s.Mode
		if mode == "" {
			mode = contracts.TrimKeep
		}
		if mode != contracts.TrimKeep && mode != contracts.TrimRemove {
			return out, fmt.Errorf("mode must be %q or %q", contracts.TrimKeep, contracts.TrimRemove)
		}
		start, end := s.StartMs, min(s.EndMs, durationMs)
		if start < 0 || start >= end {
			return out, fmt.Errorf("the part must start before it ends, within the audio")
		}
		if end-start < contracts.MinAudioClipMs {
			return out, fmt.Errorf("the part must be at least %d ms long", contracts.MinAudioClipMs)
		}
		if mode == contracts.TrimKeep && start == 0 && end == durationMs {
			return out, fmt.Errorf("keeping all of it changes nothing")
		}
		if mode == contracts.TrimRemove {
			if durationMs-(end-start) < contracts.MinAudioClipMs {
				return out, fmt.Errorf("cutting that out would leave less than %d ms", contracts.MinAudioClipMs)
			}
			switch {
			case start == 0:
				mode, start, end = contracts.TrimKeep, end, durationMs
			case end == durationMs:
				mode, start, end = contracts.TrimKeep, 0, start
			}
		}
		out.StartMs, out.EndMs, out.Mode = start, end, mode
	default:
		return out, fmt.Errorf("unknown op")
	}
	return out, nil
}

// mergeAudioEncode applies a change to the parent's encoding. Converting to
// another lossy format keeps the bitrate as close as the format allows, so a
// conversion loses no more than it has to; a lossless format has none.
func mergeAudioEncode(parent contracts.AudioEncode, c *AudioEncodeChange) (contracts.AudioEncode, error) {
	out := parent
	if c == nil {
		return out, nil
	}
	if c.Format != nil {
		format := contracts.CanonicalAudioFormat(*c.Format)
		if format == "" {
			return out, invalid("format must be one of %v", contracts.AudioFormats)
		}
		if format != out.Format {
			switch {
			case contracts.AudioLossless(format):
				out.Bitrate = 0
			case out.Bitrate > 0:
				out.Bitrate = contracts.NearestAudioBitrate(format, out.Bitrate)
			default:
				out.Bitrate = contracts.DefaultAudioBitrate(format)
			}
			out.Format = format
		}
	}
	if c.Bitrate != nil {
		if contracts.AudioLossless(out.Format) {
			if *c.Bitrate != 0 {
				return out, invalid("%s is lossless and has no bitrate", out.Format)
			}
		} else if !contracts.AudioBitrateOK(out.Format, *c.Bitrate) {
			return out, invalid("%d kbit/s is not a bitrate %s can be written at", *c.Bitrate, out.Format)
		}
		out.Bitrate = *c.Bitrate
	}
	if c.SampleRate != nil {
		if *c.SampleRate != 0 && !slices.Contains(contracts.AudioSampleRates, *c.SampleRate) {
			return out, invalid("sample_rate must be 0 or one of %v", contracts.AudioSampleRates)
		}
		out.SampleRate = *c.SampleRate
	}
	if c.Channels != nil {
		if *c.Channels < 0 || *c.Channels > 2 {
			return out, invalid("channels must be 0, 1 or 2")
		}
		out.Channels = *c.Channels
	}
	return out, nil
}

func invalid(format string, args ...any) error {
	return fmt.Errorf("%w: %s", domain.ErrInvalidInput, fmt.Sprintf(format, args...))
}
