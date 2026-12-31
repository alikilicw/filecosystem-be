package service

import (
	"fmt"
	"math"
	"slices"

	"github.com/google/uuid"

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
	// Tool is the tool page the edit was made on, for the usage log.
	Tool   string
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
	case contracts.AudioVolume:
		switch s.Mode {
		case contracts.VolumeGain, "":
			gain := math.Round(s.GainDb*10) / 10
			if math.IsNaN(gain) || math.Abs(gain) > contracts.MaxAudioGainDb {
				return out, fmt.Errorf("gain_db must be between -%d and %d", contracts.MaxAudioGainDb, contracts.MaxAudioGainDb)
			}
			if gain == 0 {
				return out, fmt.Errorf("a gain of 0 dB changes nothing")
			}
			out.Mode, out.GainDb = contracts.VolumeGain, gain
		case contracts.VolumeNormalize:
			target := s.TargetLufs
			if target == 0 {
				target = contracts.DefaultAudioLufs
			}
			target = math.Round(target)
			if target < contracts.MinAudioLufs || target > contracts.MaxAudioLufs {
				return out, fmt.Errorf("target_lufs must be between %d and %d", contracts.MinAudioLufs, contracts.MaxAudioLufs)
			}
			// The gain is the worker's to measure; whatever the client sent is
			// dropped.
			out.Mode, out.TargetLufs = contracts.VolumeNormalize, target
		default:
			return out, fmt.Errorf("mode must be %q or %q", contracts.VolumeGain, contracts.VolumeNormalize)
		}
	case contracts.AudioFade:
		in, fadeOut := s.FadeInMs, s.FadeOutMs
		if in < 0 || fadeOut < 0 || in > contracts.MaxAudioFadeMs || fadeOut > contracts.MaxAudioFadeMs {
			return out, fmt.Errorf("a fade must be between 0 and %d ms", contracts.MaxAudioFadeMs)
		}
		if in == 0 && fadeOut == 0 {
			return out, fmt.Errorf("fade in, fade out or both")
		}
		if (in > 0 && in < contracts.MinAudioClipMs) || (fadeOut > 0 && fadeOut < contracts.MinAudioClipMs) {
			return out, fmt.Errorf("a fade must be at least %d ms", contracts.MinAudioClipMs)
		}
		if in+fadeOut > durationMs {
			return out, fmt.Errorf("the fades are longer than the audio")
		}
		out.FadeInMs, out.FadeOutMs = in, fadeOut
		if fadeOut > 0 {
			// Where the fade out begins, in this version's timeline: the
			// worker needs no length to place it.
			out.StartMs = durationMs - fadeOut
		}
	case contracts.AudioSpeed:
		mode := s.Mode
		if mode == "" {
			mode = contracts.SpeedTempo
		}
		if mode != contracts.SpeedTempo && mode != contracts.SpeedRate {
			return out, fmt.Errorf("mode must be %q or %q", contracts.SpeedTempo, contracts.SpeedRate)
		}
		factor := math.Round(s.Factor*100) / 100
		if math.IsNaN(factor) || factor < contracts.MinAudioSpeed || factor > contracts.MaxAudioSpeed {
			return out, fmt.Errorf("factor must be between %g and %g", contracts.MinAudioSpeed, contracts.MaxAudioSpeed)
		}
		if factor == 1 {
			return out, fmt.Errorf("a speed of 1x changes nothing")
		}
		if float64(durationMs)/factor > contracts.MaxAudioDurationMs {
			return out, fmt.Errorf("slowed down that much the audio would be longer than %d minutes", contracts.MaxAudioDurationMs/60_000)
		}
		out.Mode, out.Factor = mode, factor
	case contracts.AudioPitch:
		if s.Semitones == 0 {
			return out, fmt.Errorf("a shift of 0 semitones changes nothing")
		}
		if s.Semitones < -contracts.MaxAudioSemitones || s.Semitones > contracts.MaxAudioSemitones {
			return out, fmt.Errorf("semitones must be between -%d and %d", contracts.MaxAudioSemitones, contracts.MaxAudioSemitones)
		}
		out.Semitones = s.Semitones
	case contracts.AudioDenoise:
		mode := s.Mode
		if mode == "" {
			mode = contracts.DenoiseMedium
		}
		if mode != contracts.DenoiseLight && mode != contracts.DenoiseMedium && mode != contracts.DenoiseStrong {
			return out, fmt.Errorf("mode must be %q, %q or %q", contracts.DenoiseLight, contracts.DenoiseMedium, contracts.DenoiseStrong)
		}
		out.Mode = mode
	case contracts.AudioSilence:
		threshold := s.ThresholdDb
		if threshold == 0 {
			threshold = contracts.DefaultSilenceDb
		}
		threshold = math.Round(threshold)
		if math.IsNaN(threshold) || threshold < contracts.MinSilenceDb || threshold > contracts.MaxSilenceDb {
			return out, fmt.Errorf("threshold_db must be between %d and %d", contracts.MinSilenceDb, contracts.MaxSilenceDb)
		}
		if s.MinSilenceMs < contracts.MinSilenceMs || s.MinSilenceMs > contracts.MaxSilenceMs {
			return out, fmt.Errorf("min_silence_ms must be between %d and %d", contracts.MinSilenceMs, contracts.MaxSilenceMs)
		}
		if s.KeepMs < 0 || s.KeepMs > contracts.MaxSilenceKeepMs {
			return out, fmt.Errorf("keep_ms must be between 0 and %d", contracts.MaxSilenceKeepMs)
		}
		if s.KeepMs >= s.MinSilenceMs {
			return out, fmt.Errorf("keeping %d ms of a pause of %d ms cuts nothing", s.KeepMs, s.MinSilenceMs)
		}
		out.ThresholdDb, out.MinSilenceMs, out.KeepMs = threshold, s.MinSilenceMs, s.KeepMs
	case contracts.AudioJoin:
		if len(s.Files) == 0 {
			return out, fmt.Errorf("at least one file is required")
		}
		if len(s.Files) > contracts.MaxAudioJoinFiles {
			return out, fmt.Errorf("at most %d files can be added at once", contracts.MaxAudioJoinFiles)
		}
		out.Files = make([]string, len(s.Files))
		for i, raw := range s.Files {
			id, err := uuid.Parse(raw)
			if err != nil {
				return out, fmt.Errorf("%q is not a file id", raw)
			}
			out.Files[i] = id.String()
		}
		if s.CrossfadeMs < 0 || s.CrossfadeMs > contracts.MaxAudioCrossfadeMs {
			return out, fmt.Errorf("crossfade_ms must be between 0 and %d", contracts.MaxAudioCrossfadeMs)
		}
		if s.CrossfadeMs > 0 && s.CrossfadeMs < contracts.MinAudioClipMs {
			return out, fmt.Errorf("a crossfade must be at least %d ms", contracts.MinAudioClipMs)
		}
		// The added files' lengths are the worker's to read; it shortens the
		// crossfade into one too short for it.
		if s.CrossfadeMs*2 > durationMs {
			return out, fmt.Errorf("the crossfade is longer than half the audio")
		}
		out.CrossfadeMs = s.CrossfadeMs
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
