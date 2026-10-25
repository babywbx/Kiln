package cmaf

import (
	"bytes"
	"math"

	"github.com/Eyevinn/mp4ff/mp4"
)

type TextSample struct {
	DecodeTime       uint64
	PresentationTime int64
	Duration         uint32
	Payload          []byte
}

type TextSegment struct {
	Timescale uint32
	BaseTime  uint64
	Duration  uint64
	Samples   []TextSample
	Events    []EventMessage
}

func (i *Init) DecodeText(raw []byte, keys KeySet) (*TextSegment, error) {
	if i.Track.Kind != KindText {
		return nil, unsupportedf(ReasonHandler, "track kind %s is not text", i.Track.Kind)
	}
	return i.DecodeTextOwned(bytes.Clone(raw), keys)
}

func (i *Init) DecodeTextOwned(raw []byte, keys KeySet) (decoded *TextSegment, err error) {
	if i.Track.Kind != KindText {
		return nil, unsupportedf(ReasonHandler, "track kind %s is not text", i.Track.Kind)
	}
	defer func() {
		if recovered := recover(); recovered != nil {
			decoded = nil
			err = unsupportedf(ReasonMalformed, "text segment crashed the box parser: %v", recovered)
		}
	}()

	segment, err := i.decodeMediaSegment(raw, keys)
	if err != nil {
		return nil, err
	}
	base, duration, err := segmentTiming(segment, i.di, i.Track.ID)
	if err != nil {
		return nil, err
	}
	trex := trackTrex(i.di, i.Track.ID)
	result := &TextSegment{
		Timescale: i.Track.Timescale,
		BaseTime:  base,
		Duration:  duration,
		Events:    eventMessages(segment),
	}
	var samples []mp4.FullSample
	for _, fragment := range segment.Fragments {
		samples, err = fragment.AppendFullSamples(samples[:0], trex)
		if err != nil {
			return nil, unsupportedf(ReasonMalformed, "read text samples: %v", err)
		}
		for _, sample := range samples {
			if sample.DecodeTime > math.MaxInt64 {
				return nil, unsupportedf(ReasonMalformed, "text sample decode time overflows presentation time")
			}
			decodeTime := int64(sample.DecodeTime)
			offset := int64(sample.CompositionTimeOffset)
			if offset > 0 && decodeTime > math.MaxInt64-offset {
				return nil, unsupportedf(ReasonMalformed, "text sample presentation time overflows")
			}
			result.Samples = append(result.Samples, TextSample{
				DecodeTime:       sample.DecodeTime,
				PresentationTime: decodeTime + offset,
				Duration:         sample.Dur,
				Payload:          bytes.Clone(sample.Data),
			})
		}
	}
	return result, nil
}

func trackTrex(di mp4.DecryptInfo, trackID uint32) *mp4.TrexBox {
	for _, info := range di.TrackInfos {
		if info.TrackID == trackID {
			return info.Trex
		}
	}
	return nil
}
