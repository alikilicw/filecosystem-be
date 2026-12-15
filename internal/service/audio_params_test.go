package service

import (
	"reflect"
	"strings"
	"testing"

	"github.com/alikilicw/filecosystem-be/internal/contracts"
	"github.com/alikilicw/filecosystem-be/internal/domain"
)

func TestNormalizeAudioStep(t *testing.T) {
	const dur = 10_000
	trim := func(start, end int64, mode string) contracts.AudioStep {
		return contracts.AudioStep{Op: contracts.AudioTrim, StartMs: start, EndMs: end, Mode: mode}
	}
	for _, tc := range []struct {
		name string
		in   contracts.AudioStep
		want *contracts.AudioStep
	}{
		{"keep", trim(1000, 4000, ""), &contracts.AudioStep{Op: contracts.AudioTrim, StartMs: 1000, EndMs: 4000, Mode: contracts.TrimKeep}},
		{"end past the audio is clamped", trim(1000, 99_000, contracts.TrimKeep), &contracts.AudioStep{Op: contracts.AudioTrim, StartMs: 1000, EndMs: dur, Mode: contracts.TrimKeep}},
		{"remove from the start keeps the rest", trim(0, 3000, contracts.TrimRemove), &contracts.AudioStep{Op: contracts.AudioTrim, StartMs: 3000, EndMs: dur, Mode: contracts.TrimKeep}},
		{"remove to the end keeps the start", trim(6000, dur, contracts.TrimRemove), &contracts.AudioStep{Op: contracts.AudioTrim, StartMs: 0, EndMs: 6000, Mode: contracts.TrimKeep}},
		{"remove the middle", trim(2000, 3000, contracts.TrimRemove), &contracts.AudioStep{Op: contracts.AudioTrim, StartMs: 2000, EndMs: 3000, Mode: contracts.TrimRemove}},
		{"keep everything", trim(0, dur, contracts.TrimKeep), nil},
		{"remove everything", trim(0, dur, contracts.TrimRemove), nil},
		{"too short", trim(1000, 1050, contracts.TrimKeep), nil},
		{"backwards", trim(4000, 1000, contracts.TrimKeep), nil},
		{"negative", trim(-1, 1000, contracts.TrimKeep), nil},
		{"bad mode", trim(1000, 2000, "chop"), nil},
		{"bad op", contracts.AudioStep{Op: "louder"}, nil},
	} {
		got, err := normalizeAudioStep(tc.in, dur)
		if tc.want == nil {
			if err == nil {
				t.Errorf("%s: accepted as %+v", tc.name, got)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s: %v", tc.name, err)
			continue
		}
		if !reflect.DeepEqual(got, *tc.want) {
			t.Errorf("%s: got %+v, want %+v", tc.name, got, *tc.want)
		}
	}
}

func TestMergeAudioEncode(t *testing.T) {
	str := func(s string) *string { return &s }
	num := func(n int) *int { return &n }
	mp3 := contracts.AudioEncode{Format: contracts.AudioMP3, Bitrate: 320}
	wav := contracts.AudioEncode{Format: contracts.AudioWAV}

	for _, tc := range []struct {
		name   string
		parent contracts.AudioEncode
		change *AudioEncodeChange
		want   *contracts.AudioEncode
	}{
		{"nothing", mp3, nil, &mp3},
		{"lossy to lossy keeps the bitrate", mp3, &AudioEncodeChange{Format: str("m4a")}, &contracts.AudioEncode{Format: contracts.AudioM4A, Bitrate: 320}},
		{"opus tops out at 256", mp3, &AudioEncodeChange{Format: str("opus")}, &contracts.AudioEncode{Format: contracts.AudioOpus, Bitrate: 256}},
		{"to lossless drops the bitrate", mp3, &AudioEncodeChange{Format: str("flac")}, &contracts.AudioEncode{Format: contracts.AudioFLAC}},
		{"lossless to lossy takes the default", wav, &AudioEncodeChange{Format: str("mp3")}, &contracts.AudioEncode{Format: contracts.AudioMP3, Bitrate: 192}},
		{"aac is m4a", wav, &AudioEncodeChange{Format: str("AAC"), Bitrate: num(128)}, &contracts.AudioEncode{Format: contracts.AudioM4A, Bitrate: 128}},
		{"compress to mono", mp3, &AudioEncodeChange{Bitrate: num(64), Channels: num(1)}, &contracts.AudioEncode{Format: contracts.AudioMP3, Bitrate: 64, Channels: 1}},
		{"resample", mp3, &AudioEncodeChange{SampleRate: num(44100)}, &contracts.AudioEncode{Format: contracts.AudioMP3, Bitrate: 320, SampleRate: 44100}},
		{"unknown format", mp3, &AudioEncodeChange{Format: str("wma")}, nil},
		{"odd bitrate", mp3, &AudioEncodeChange{Bitrate: num(100)}, nil},
		{"vorbis too low", mp3, &AudioEncodeChange{Format: str("ogg"), Bitrate: num(32)}, nil},
		{"bitrate on lossless", wav, &AudioEncodeChange{Bitrate: num(128)}, nil},
		{"odd sample rate", mp3, &AudioEncodeChange{SampleRate: num(12345)}, nil},
		{"surround", mp3, &AudioEncodeChange{Channels: num(6)}, nil},
	} {
		got, err := mergeAudioEncode(tc.parent, tc.change)
		if tc.want == nil {
			if err == nil {
				t.Errorf("%s: accepted as %+v", tc.name, got)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s: %v", tc.name, err)
			continue
		}
		if got != *tc.want {
			t.Errorf("%s: got %+v, want %+v", tc.name, got, *tc.want)
		}
	}
}

func TestInFormat(t *testing.T) {
	source := domain.Job{Operation: contracts.OpSource, ResultName: "take.aiff"}
	if inFormat(source, contracts.AudioWAV) {
		t.Error("an AIFF is not a WAV yet")
	}
	source.ResultName = "take.WAV"
	if !inFormat(source, contracts.AudioWAV) {
		t.Error("a WAV is a WAV")
	}
	if !inFormat(domain.Job{Operation: contracts.OpEdit}, contracts.AudioMP3) {
		t.Error("an edit is written in its format")
	}
}

func TestNormalizeVolumeAndFade(t *testing.T) {
	const dur = 10_000
	ok := []struct {
		name string
		in   contracts.AudioStep
		want contracts.AudioStep
	}{
		{"gain rounds", contracts.AudioStep{Op: contracts.AudioVolume, Mode: contracts.VolumeGain, GainDb: 3.04},
			contracts.AudioStep{Op: contracts.AudioVolume, Mode: contracts.VolumeGain, GainDb: 3}},
		{"normalize default", contracts.AudioStep{Op: contracts.AudioVolume, Mode: contracts.VolumeNormalize, GainDb: 9, Measured: true},
			contracts.AudioStep{Op: contracts.AudioVolume, Mode: contracts.VolumeNormalize, TargetLufs: contracts.DefaultAudioLufs}},
		{"fade both", contracts.AudioStep{Op: contracts.AudioFade, FadeInMs: 2000, FadeOutMs: 3000},
			contracts.AudioStep{Op: contracts.AudioFade, FadeInMs: 2000, FadeOutMs: 3000, StartMs: 7000}},
		{"fade in only", contracts.AudioStep{Op: contracts.AudioFade, FadeInMs: 500, StartMs: 4},
			contracts.AudioStep{Op: contracts.AudioFade, FadeInMs: 500}},
	}
	for _, tc := range ok {
		got, err := normalizeAudioStep(tc.in, dur)
		if err != nil || !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: got %+v, %v; want %+v", tc.name, got, err, tc.want)
		}
	}
	bad := []contracts.AudioStep{
		{Op: contracts.AudioVolume, Mode: contracts.VolumeGain, GainDb: 0},
		{Op: contracts.AudioVolume, Mode: contracts.VolumeGain, GainDb: 25},
		{Op: contracts.AudioVolume, Mode: contracts.VolumeNormalize, TargetLufs: -40},
		{Op: contracts.AudioVolume, Mode: "loud"},
		{Op: contracts.AudioFade},
		{Op: contracts.AudioFade, FadeInMs: 50},
		{Op: contracts.AudioFade, FadeInMs: 6000, FadeOutMs: 6000},
		{Op: contracts.AudioFade, FadeOutMs: -1},
	}
	for _, in := range bad {
		if got, err := normalizeAudioStep(in, dur); err == nil {
			t.Errorf("%+v: accepted as %+v", in, got)
		}
	}
}

func TestNormalizeSpeedPitchDenoiseSilenceJoin(t *testing.T) {
	const dur = 10_000
	id := "6f1c9a52-6a1e-4a5f-9d8e-2b1f0c3d4e5f"
	ok := []struct {
		name string
		in   contracts.AudioStep
		want contracts.AudioStep
	}{
		{"speed defaults to keeping the pitch", contracts.AudioStep{Op: contracts.AudioSpeed, Factor: 1.254, StartMs: 9},
			contracts.AudioStep{Op: contracts.AudioSpeed, Mode: contracts.SpeedTempo, Factor: 1.25}},
		{"speed like a record", contracts.AudioStep{Op: contracts.AudioSpeed, Mode: contracts.SpeedRate, Factor: 0.8},
			contracts.AudioStep{Op: contracts.AudioSpeed, Mode: contracts.SpeedRate, Factor: 0.8}},
		{"pitch down", contracts.AudioStep{Op: contracts.AudioPitch, Semitones: -3},
			contracts.AudioStep{Op: contracts.AudioPitch, Semitones: -3}},
		{"denoise default", contracts.AudioStep{Op: contracts.AudioDenoise},
			contracts.AudioStep{Op: contracts.AudioDenoise, Mode: contracts.DenoiseMedium}},
		{"silence default threshold", contracts.AudioStep{Op: contracts.AudioSilence, MinSilenceMs: 700, KeepMs: 200},
			contracts.AudioStep{Op: contracts.AudioSilence, ThresholdDb: contracts.DefaultSilenceDb, MinSilenceMs: 700, KeepMs: 200}},
		{"join", contracts.AudioStep{Op: contracts.AudioJoin, Files: []string{strings.ToUpper(id)}, CrossfadeMs: 2000},
			contracts.AudioStep{Op: contracts.AudioJoin, Files: []string{id}, CrossfadeMs: 2000}},
	}
	for _, tc := range ok {
		got, err := normalizeAudioStep(tc.in, dur)
		if err != nil || !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: got %+v, %v; want %+v", tc.name, got, err, tc.want)
		}
	}
	bad := []contracts.AudioStep{
		{Op: contracts.AudioSpeed, Factor: 1},
		{Op: contracts.AudioSpeed, Factor: 0.25},
		{Op: contracts.AudioSpeed, Factor: 3},
		{Op: contracts.AudioSpeed, Factor: 1.5, Mode: "chipmunk"},
		{Op: contracts.AudioPitch},
		{Op: contracts.AudioPitch, Semitones: 13},
		{Op: contracts.AudioDenoise, Mode: "max"},
		{Op: contracts.AudioSilence, MinSilenceMs: 100},
		{Op: contracts.AudioSilence, MinSilenceMs: 500, KeepMs: 500},
		{Op: contracts.AudioSilence, MinSilenceMs: 500, ThresholdDb: -10},
		{Op: contracts.AudioJoin},
		{Op: contracts.AudioJoin, Files: []string{"nope"}},
		{Op: contracts.AudioJoin, Files: []string{id}, CrossfadeMs: 6000},
		{Op: contracts.AudioJoin, Files: []string{id}, CrossfadeMs: 50},
	}
	for _, in := range bad {
		if got, err := normalizeAudioStep(in, dur); err == nil {
			t.Errorf("%+v: accepted as %+v", in, got)
		}
	}
	// Slowed to half, two hours would be four.
	if _, err := normalizeAudioStep(contracts.AudioStep{Op: contracts.AudioSpeed, Factor: 0.5}, contracts.MaxAudioDurationMs); err == nil {
		t.Error("slowing past the length limit was accepted")
	}
}
