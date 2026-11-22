package cmaf

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"sync"
	"time"

	"github.com/Eyevinn/mp4ff/bits"
	"github.com/Eyevinn/mp4ff/mp4"
)

const (
	maxPooledPartItems   = 4096
	maxPooledPartCurrent = 2048
	maxPooledPartBytes   = 1 << 20
)

type partWorkspace struct {
	dec         mp4.FragmentDecoder
	sr          *bits.FixedSliceReader
	items       []queuedPartSample
	fragSamples []mp4.FullSample
	current     []mp4.FullSample
	encodeBuf   []byte
	encFrag     *mp4.Fragment
}

var partWorkspacePool = sync.Pool{
	New: func() any {
		return &partWorkspace{
			sr: bits.NewFixedSliceReader(nil),
		}
	},
}

func acquirePartWorkspace() *partWorkspace {
	return partWorkspacePool.Get().(*partWorkspace)
}

func releasePartWorkspace(ws *partWorkspace) {
	if cap(ws.items) > maxPooledPartItems {
		ws.items = nil
	} else {
		clear(ws.items)
		ws.items = ws.items[:0]
	}
	if cap(ws.fragSamples) > maxPooledPartItems {
		ws.fragSamples = nil
	} else {
		clear(ws.fragSamples)
		ws.fragSamples = ws.fragSamples[:0]
	}
	if cap(ws.current) > maxPooledPartCurrent {
		ws.current = nil
	} else {
		clear(ws.current)
		ws.current = ws.current[:0]
	}
	if cap(ws.encodeBuf) > maxPooledPartBytes {
		ws.encodeBuf = nil
	} else {
		ws.encodeBuf = ws.encodeBuf[:0]
	}
	ws.sr.Reset(nil)
	if ws.encFrag != nil {
		_ = ws.encFrag.Reset(1)
	}
	partWorkspacePool.Put(ws)
}

func isSimpleFragmentStream(raw []byte) bool {
	if len(raw) < 16 {
		return false
	}
	sawMoof := false
	expectMdat := false
	for pos := 0; pos < len(raw); {
		if len(raw)-pos < 8 {
			return false
		}
		size := uint64(binary.BigEndian.Uint32(raw[pos : pos+4]))
		if size < 8 || size > uint64(len(raw)-pos) {
			return false
		}
		typ := binary.BigEndian.Uint32(raw[pos+4 : pos+8])
		switch typ {
		case fourccStyp, fourccSidx:
			if sawMoof || expectMdat {
				return false
			}
		case fourccMoof:
			if expectMdat {
				return false
			}
			sawMoof = true
			expectMdat = true
		case fourccMdat:
			if !expectMdat {
				return false
			}
			expectMdat = false
		default:
			return false
		}
		pos += int(size)
	}
	return sawMoof && !expectMdat
}

func RewritePartSequence(file io.ReadWriteSeeker, sequence uint32) error {
	if file == nil {
		return unsupportedf(ReasonMalformed, "nil part file")
	}
	end, err := file.Seek(0, io.SeekEnd)
	if err != nil || end <= 0 {
		return unsupportedf(ReasonMalformed, "read part size: %v", err)
	}
	for offset := int64(0); offset < end; {
		typ, payload, boxEnd, boxErr := readPartBox(file, offset, end)
		if boxErr != nil {
			return boxErr
		}
		if typ == "moof" {
			for child := payload; child < boxEnd; {
				childType, childPayload, childEnd, childErr := readPartBox(file, child, boxEnd)
				if childErr != nil {
					return childErr
				}
				if childType == "mfhd" {
					if childEnd-childPayload < 8 {
						return unsupportedf(ReasonMalformed, "mfhd payload is truncated")
					}
					if _, err := file.Seek(childPayload+4, io.SeekStart); err != nil {
						return fmt.Errorf("seek mfhd sequence: %w", err)
					}
					var encoded [4]byte
					binary.BigEndian.PutUint32(encoded[:], sequence)
					if _, err := file.Write(encoded[:]); err != nil {
						return fmt.Errorf("write mfhd sequence: %w", err)
					}
					return nil
				}
				child = childEnd
			}
		}
		offset = boxEnd
	}
	return unsupportedf(ReasonMalformed, "part has no mfhd box")
}

func readPartBox(file io.ReadSeeker, offset, limit int64) (string, int64, int64, error) {
	if limit-offset < 8 {
		return "", 0, 0, unsupportedf(ReasonMalformed, "box header is truncated")
	}
	if _, err := file.Seek(offset, io.SeekStart); err != nil {
		return "", 0, 0, fmt.Errorf("seek box header: %w", err)
	}
	var header [16]byte
	if _, err := io.ReadFull(file, header[:8]); err != nil {
		return "", 0, 0, unsupportedf(ReasonMalformed, "read box header: %v", err)
	}
	size := uint64(binary.BigEndian.Uint32(header[:4]))
	headerSize := int64(8)
	switch size {
	case 1:
		if limit-offset < 16 {
			return "", 0, 0, unsupportedf(ReasonMalformed, "extended box header is truncated")
		}
		if _, err := io.ReadFull(file, header[8:16]); err != nil {
			return "", 0, 0, unsupportedf(ReasonMalformed, "read extended box header: %v", err)
		}
		size = binary.BigEndian.Uint64(header[8:16])
		headerSize = 16
	case 0:
		size = uint64(limit - offset)
	}
	if size < uint64(headerSize) || size > uint64(limit-offset) {
		return "", 0, 0, unsupportedf(ReasonMalformed, "invalid box size %d", size)
	}
	return string(header[4:8]), offset + headerSize, offset + int64(size), nil
}

type Part struct {
	Data           []byte
	BaseTime       uint64
	Duration       uint64
	Independent    bool
	Events         []EventMessage
	SequenceOffset int64
}

type queuedPartSample struct {
	sample mp4.FullSample
	events []EventMessage
}

func (i *Init) SplitParts(clearSegment []byte, target time.Duration) (parts []Part, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			parts = nil
			err = unsupportedf(ReasonMalformed, "part split crashed the box parser: %v", recovered)
		}
	}()
	return i.splitParts(clearSegment, target, nil)
}

func (i *Init) SplitPartsFromSequence(
	clearSegment []byte,
	target time.Duration,
	firstSequence uint32,
) (parts []Part, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			parts = nil
			err = unsupportedf(ReasonMalformed, "part split crashed the box parser: %v", recovered)
		}
	}()
	return i.splitParts(clearSegment, target, &firstSequence)
}

func (i *Init) SplitPartsEach(
	clearSegment []byte,
	target time.Duration,
	emit func(Part) error,
) (err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			err = unsupportedf(ReasonMalformed, "part split crashed the box parser: %v", recovered)
		}
	}()
	return i.splitPartsEach(clearSegment, target, emit)
}

func (i *Init) splitPartsEach(clearSegment []byte, target time.Duration, emit func(Part) error) error {
	if i == nil {
		return unsupportedf(ReasonMalformed, "nil init segment")
	}
	if target <= 0 {
		return unsupportedf(ReasonMalformed, "part target must be positive")
	}
	if i.Track.Timescale == 0 {
		return unsupportedf(ReasonMalformed, "track timescale is zero")
	}
	targetTicks, err := durationTicks(target, i.Track.Timescale)
	if err != nil {
		return err
	}

	ws := acquirePartWorkspace()
	defer releasePartWorkspace(ws)

	var samples []queuedPartSample
	var sourceSequence uint32
	if isSimpleFragmentStream(clearSegment) {
		samples, sourceSequence, _, err = i.partSamplesFast(clearSegment, ws)
		if err != nil {
			return err
		}
	} else {
		file, decErr := decodeOwnedSegment(clearSegment)
		if decErr != nil {
			return unsupportedf(ReasonMalformed, "decode clear media segment: %v", decErr)
		}
		if len(file.Segments) != 1 {
			return unsupportedf(ReasonNotFragmented, "expected 1 media segment, got %d", len(file.Segments))
		}
		samples, sourceSequence, _, err = i.partSamples(file.Segments[0])
		if err != nil {
			return err
		}
	}

	current := ws.current[:0]
	var currentEvents []EventMessage
	var currentDuration uint64
	sequence := sourceSequence
	sequenceExhausted := false
	flush := func() error {
		if sequenceExhausted {
			return unsupportedf(ReasonMalformed, "part sequence overflows uint32")
		}
		part, encErr := i.encodePartStreaming(ws, sequence, current, currentEvents, currentDuration)
		if encErr != nil {
			return encErr
		}
		if emit != nil {
			if emitErr := emit(part); emitErr != nil {
				return emitErr
			}
		}
		if sequence == math.MaxUint32 {
			sequenceExhausted = true
		} else {
			sequence++
		}
		current = current[:0]
		currentEvents = nil
		currentDuration = 0
		return nil
	}

	for _, item := range samples {
		current = append(current, item.sample)
		currentEvents = append(currentEvents, item.events...)
		if currentDuration > math.MaxUint64-uint64(item.sample.Dur) {
			ws.current = current
			return unsupportedf(ReasonMalformed, "part duration overflows")
		}
		currentDuration += uint64(item.sample.Dur)
		if currentDuration >= targetTicks {
			if err := flush(); err != nil {
				ws.current = current
				return err
			}
		}
	}
	if len(current) > 0 {
		if err := flush(); err != nil {
			ws.current = current
			return err
		}
	}
	ws.current = current
	return nil
}

func (i *Init) splitParts(clearSegment []byte, target time.Duration, requestedSequence *uint32) ([]Part, error) {
	if i == nil {
		return nil, unsupportedf(ReasonMalformed, "nil init segment")
	}
	if target <= 0 {
		return nil, unsupportedf(ReasonMalformed, "part target must be positive")
	}
	if i.Track.Timescale == 0 {
		return nil, unsupportedf(ReasonMalformed, "track timescale is zero")
	}
	targetTicks, err := durationTicks(target, i.Track.Timescale)
	if err != nil {
		return nil, err
	}

	ws := acquirePartWorkspace()
	defer releasePartWorkspace(ws)

	var samples []queuedPartSample
	var sourceSequence uint32
	if isSimpleFragmentStream(clearSegment) {
		samples, sourceSequence, _, err = i.partSamplesFast(clearSegment, ws)
		if err != nil {
			return nil, err
		}
	} else {
		file, decErr := decodeOwnedSegment(clearSegment)
		if decErr != nil {
			return nil, unsupportedf(ReasonMalformed, "decode clear media segment: %v", decErr)
		}
		if len(file.Segments) != 1 {
			return nil, unsupportedf(ReasonNotFragmented, "expected 1 media segment, got %d", len(file.Segments))
		}
		samples, sourceSequence, _, err = i.partSamples(file.Segments[0])
		if err != nil {
			return nil, err
		}
	}

	numParts := 0
	totalPayload := 0
	hasEvents := false
	var scanDur uint64
	for idx := range samples {
		if len(samples[idx].events) > 0 {
			hasEvents = true
		}
		totalPayload += len(samples[idx].sample.Data)
		if scanDur > math.MaxUint64-uint64(samples[idx].sample.Dur) {
			return nil, unsupportedf(ReasonMalformed, "part duration overflows")
		}
		scanDur += uint64(samples[idx].sample.Dur)
		if scanDur >= targetTicks {
			numParts++
			scanDur = 0
		}
	}
	if scanDur > 0 {
		numParts++
	}

	var sharedSW *bits.FixedSliceWriter
	var sharedSlab []byte
	if !hasEvents && numParts > 0 {
		slabSize := totalPayload + numParts*128 + len(samples)*16
		sharedSlab = make([]byte, slabSize)
		sharedSW = bits.NewFixedSliceWriterFromSlice(sharedSlab)
	}

	parts := make([]Part, 0, max(numParts, 1))
	current := ws.current[:0]
	var currentEvents []EventMessage
	var currentDuration uint64
	sequence := sourceSequence
	if requestedSequence != nil {
		sequence = *requestedSequence
	}
	sequenceExhausted := false
	flush := func() error {
		if sequenceExhausted {
			return unsupportedf(ReasonMalformed, "part sequence overflows uint32")
		}
		part, err := i.encodePartWithWorkspace(ws, sharedSW, sharedSlab, sequence, current, currentEvents, currentDuration)
		if err != nil {
			return err
		}
		parts = append(parts, part)
		if sequence == math.MaxUint32 {
			sequenceExhausted = true
		} else {
			sequence++
		}
		current = current[:0]
		currentEvents = nil
		currentDuration = 0
		return nil
	}

	for _, item := range samples {
		current = append(current, item.sample)
		currentEvents = append(currentEvents, item.events...)
		if currentDuration > math.MaxUint64-uint64(item.sample.Dur) {
			ws.current = current
			return nil, unsupportedf(ReasonMalformed, "part duration overflows")
		}
		currentDuration += uint64(item.sample.Dur)
		if currentDuration >= targetTicks {
			if err := flush(); err != nil {
				ws.current = current
				return nil, err
			}
		}
	}
	if len(current) > 0 {
		if err := flush(); err != nil {
			ws.current = current
			return nil, err
		}
	}
	ws.current = current
	return parts, nil
}

func durationTicks(target time.Duration, timescale uint32) (uint64, error) {
	seconds := uint64(target / time.Second)
	remainder := uint64(target % time.Second)
	remainderTicks := remainder * uint64(timescale) / uint64(time.Second)
	if seconds > (math.MaxUint64-remainderTicks)/uint64(timescale) {
		return 0, unsupportedf(ReasonMalformed, "part target overflows track timescale")
	}
	ticks := seconds*uint64(timescale) + remainderTicks
	if ticks == 0 {
		ticks = 1
	}
	return ticks, nil
}

func (i *Init) partSamples(segment *mp4.MediaSegment) ([]queuedPartSample, uint32, uint64, error) {
	if segment == nil || len(segment.Fragments) == 0 {
		return nil, 0, 0, unsupportedf(ReasonNotFragmented, "media segment has no fragment")
	}
	var totalSamples int
	var maxFragSamples int
	for _, fragment := range segment.Fragments {
		if fragment == nil || fragment.Moof == nil {
			continue
		}
		var fragCount int
		for _, traf := range fragment.Moof.Trafs {
			for _, trun := range traf.Truns {
				fragCount += int(trun.SampleCount())
			}
		}
		totalSamples += fragCount
		if fragCount > maxFragSamples {
			maxFragSamples = fragCount
		}
	}

	trex := trackTrex(i.di, i.Track.ID)
	items := make([]queuedPartSample, 0, totalSamples)
	fragmentEvents := eventsByFragment(segment)
	fragmentSamples := make([]mp4.FullSample, 0, maxFragSamples)
	var firstSequence uint32
	var expectedDecodeTime uint64
	var totalTicks uint64
	haveExpectedDecodeTime := false

	for fragmentIndex, fragment := range segment.Fragments {
		if fragment == nil || fragment.Moof == nil || fragment.Moof.Mfhd == nil || fragment.Mdat == nil {
			return nil, 0, 0, unsupportedf(ReasonNotFragmented, "fragment %d is incomplete", fragmentIndex)
		}
		if fragmentIndex == 0 {
			firstSequence = fragment.Moof.Mfhd.SequenceNumber
		}
		if len(fragment.Moof.Trafs) != 1 || fragment.Moof.Trafs[0].Tfhd == nil ||
			fragment.Moof.Trafs[0].Tfhd.TrackID != i.Track.ID {
			return nil, 0, 0, unsupportedf(ReasonNotFragmented, "fragment %d is not single-track track %d", fragmentIndex, i.Track.ID)
		}
		if fragment.Moof.Trafs[0].Tfdt == nil {
			return nil, 0, 0, unsupportedf(ReasonNotFragmented, "fragment %d has no tfdt", fragmentIndex)
		}
		var err error
		fragmentSamples, err = fragment.AppendFullSamples(fragmentSamples[:0], trex)
		if err != nil {
			return nil, 0, 0, unsupportedf(ReasonMalformed, "read fragment %d samples: %v", fragmentIndex, err)
		}
		if len(fragmentSamples) == 0 {
			return nil, 0, 0, unsupportedf(ReasonNotFragmented, "fragment %d has no samples", fragmentIndex)
		}
		for sampleIndex, sample := range fragmentSamples {
			if sample.Dur == 0 {
				return nil, 0, 0, unsupportedf(ReasonMalformed, "fragment %d sample %d has zero duration", fragmentIndex, sampleIndex)
			}
			if uint64(sample.Size) != uint64(len(sample.Data)) {
				return nil, 0, 0, unsupportedf(ReasonMalformed, "fragment %d sample %d data size mismatch", fragmentIndex, sampleIndex)
			}
			if haveExpectedDecodeTime && sample.DecodeTime != expectedDecodeTime {
				return nil, 0, 0, unsupportedf(
					ReasonMalformed,
					"fragment %d sample %d decode time %d, want %d",
					fragmentIndex,
					sampleIndex,
					sample.DecodeTime,
					expectedDecodeTime,
				)
			}
			if sample.DecodeTime > math.MaxUint64-uint64(sample.Dur) {
				return nil, 0, 0, unsupportedf(ReasonMalformed, "fragment %d sample %d decode time overflows", fragmentIndex, sampleIndex)
			}
			expectedDecodeTime = sample.DecodeTime + uint64(sample.Dur)
			haveExpectedDecodeTime = true
			totalTicks += uint64(sample.Dur)
			item := queuedPartSample{sample: sample}
			if sampleIndex == 0 {
				item.events = fragmentEvents[fragmentIndex]
			}
			items = append(items, item)
		}
	}
	return items, firstSequence, totalTicks, nil
}

func (i *Init) partSamplesFast(raw []byte, ws *partWorkspace) ([]queuedPartSample, uint32, uint64, error) {
	trex := trackTrex(i.di, i.Track.ID)
	ws.sr.Reset(raw)
	items := ws.items[:0]
	fragSamples := ws.fragSamples[:0]
	var firstSequence uint32
	var expectedDecodeTime uint64
	var totalTicks uint64
	haveExpectedDecodeTime := false
	fragmentIndex := 0

	for {
		fragment, err := ws.dec.DecodeSR(ws.sr, uint64(ws.sr.GetPos()))
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			ws.items = items
			ws.fragSamples = fragSamples
			return nil, 0, 0, unsupportedf(ReasonMalformed, "decode clear media segment: %v", err)
		}
		if fragment == nil || fragment.Moof == nil || fragment.Moof.Mfhd == nil || fragment.Mdat == nil {
			ws.items = items
			ws.fragSamples = fragSamples
			return nil, 0, 0, unsupportedf(ReasonNotFragmented, "fragment %d is incomplete", fragmentIndex)
		}
		if fragmentIndex == 0 {
			firstSequence = fragment.Moof.Mfhd.SequenceNumber
		}
		if len(fragment.Moof.Trafs) != 1 || fragment.Moof.Trafs[0].Tfhd == nil ||
			fragment.Moof.Trafs[0].Tfhd.TrackID != i.Track.ID {
			ws.items = items
			ws.fragSamples = fragSamples
			return nil, 0, 0, unsupportedf(ReasonNotFragmented, "fragment %d is not single-track track %d", fragmentIndex, i.Track.ID)
		}
		if fragment.Moof.Trafs[0].Tfdt == nil {
			ws.items = items
			ws.fragSamples = fragSamples
			return nil, 0, 0, unsupportedf(ReasonNotFragmented, "fragment %d has no tfdt", fragmentIndex)
		}
		fragSamples, err = fragment.AppendFullSamples(fragSamples[:0], trex)
		if err != nil {
			ws.items = items
			ws.fragSamples = fragSamples
			return nil, 0, 0, unsupportedf(ReasonMalformed, "read fragment %d samples: %v", fragmentIndex, err)
		}
		if len(fragSamples) == 0 {
			ws.items = items
			ws.fragSamples = fragSamples
			return nil, 0, 0, unsupportedf(ReasonNotFragmented, "fragment %d has no samples", fragmentIndex)
		}
		for sampleIndex, sample := range fragSamples {
			if sample.Dur == 0 {
				ws.items = items
				ws.fragSamples = fragSamples
				return nil, 0, 0, unsupportedf(ReasonMalformed, "fragment %d sample %d has zero duration", fragmentIndex, sampleIndex)
			}
			if uint64(sample.Size) != uint64(len(sample.Data)) {
				ws.items = items
				ws.fragSamples = fragSamples
				return nil, 0, 0, unsupportedf(ReasonMalformed, "fragment %d sample %d data size mismatch", fragmentIndex, sampleIndex)
			}
			if haveExpectedDecodeTime && sample.DecodeTime != expectedDecodeTime {
				ws.items = items
				ws.fragSamples = fragSamples
				return nil, 0, 0, unsupportedf(
					ReasonMalformed,
					"fragment %d sample %d decode time %d, want %d",
					fragmentIndex,
					sampleIndex,
					sample.DecodeTime,
					expectedDecodeTime,
				)
			}
			if sample.DecodeTime > math.MaxUint64-uint64(sample.Dur) {
				ws.items = items
				ws.fragSamples = fragSamples
				return nil, 0, 0, unsupportedf(ReasonMalformed, "fragment %d sample %d decode time overflows", fragmentIndex, sampleIndex)
			}
			expectedDecodeTime = sample.DecodeTime + uint64(sample.Dur)
			haveExpectedDecodeTime = true
			totalTicks += uint64(sample.Dur)
			items = append(items, queuedPartSample{sample: sample})
		}
		fragmentIndex++
	}
	ws.items = items
	ws.fragSamples = fragSamples
	if fragmentIndex == 0 {
		return nil, 0, 0, unsupportedf(ReasonNotFragmented, "media segment has no fragment")
	}
	return items, firstSequence, totalTicks, nil
}

func (i *Init) encodePartWithWorkspace(
	ws *partWorkspace,
	sharedSW *bits.FixedSliceWriter,
	sharedSlab []byte,
	sequence uint32,
	samples []mp4.FullSample,
	events []EventMessage,
	duration uint64,
) (Part, error) {
	if len(samples) == 0 {
		return Part{}, unsupportedf(ReasonMalformed, "cannot encode an empty part")
	}
	var fragment *mp4.Fragment
	var err error
	if ws != nil && ws.encFrag != nil {
		ws.encFrag.Moof.Traf.Tfhd.TrackID = i.Track.ID
		if resetErr := ws.encFrag.Reset(sequence); resetErr == nil {
			fragment = ws.encFrag
		}
	}
	if fragment == nil {
		fragment, err = mp4.CreateFragment(sequence, i.Track.ID)
		if err != nil {
			return Part{}, fmt.Errorf("create part fragment: %w", err)
		}
		if ws != nil && ws.encFrag == nil {
			ws.encFrag = fragment
		}
	}
	for _, event := range events {
		fragment.AddEmsg(eventBox(event))
	}
	fragment.AddFullSamples(samples)
	size := fragment.Size()
	if size > uint64(maxInt()) {
		return Part{}, unsupportedf(ReasonMalformed, "encoded part is too large")
	}
	var data []byte
	if sharedSW != nil && len(events) == 0 && sharedSW.Capacity()-sharedSW.Offset() >= int(size) {
		start := sharedSW.Offset()
		if err := fragment.EncodeSW(sharedSW); err != nil {
			return Part{}, fmt.Errorf("encode part fragment: %w", err)
		}
		if accErr := sharedSW.AccError(); accErr != nil {
			return Part{}, fmt.Errorf("encode part fragment: %w", accErr)
		}
		end := sharedSW.Offset()
		data = sharedSlab[start:end:end]
	} else {
		data = make([]byte, int(size))
		sw := bits.NewFixedSliceWriterFromSlice(data)
		if err := fragment.EncodeSW(sw); err != nil {
			return Part{}, fmt.Errorf("encode part fragment: %w", err)
		}
		if accErr := sw.AccError(); accErr != nil {
			return Part{}, fmt.Errorf("encode part fragment: %w", accErr)
		}
	}
	seqOffset := int64(20)
	if len(events) > 0 || len(data) < 24 || binary.BigEndian.Uint32(data[12:16]) != fourccMfhd {
		seqOffset = findPartSequenceOffset(data)
	}
	independent := i.Track.Kind != KindVideo || samples[0].IsSync()
	return Part{
		Data:           data,
		BaseTime:       samples[0].DecodeTime,
		Duration:       duration,
		Independent:    independent,
		Events:         cloneEvents(events),
		SequenceOffset: seqOffset,
	}, nil
}

func (i *Init) encodePartStreaming(
	ws *partWorkspace,
	sequence uint32,
	samples []mp4.FullSample,
	events []EventMessage,
	duration uint64,
) (Part, error) {
	if len(samples) == 0 {
		return Part{}, unsupportedf(ReasonMalformed, "cannot encode an empty part")
	}
	var fragment *mp4.Fragment
	var err error
	if ws != nil && ws.encFrag != nil && len(events) == 0 {
		ws.encFrag.Moof.Traf.Tfhd.TrackID = i.Track.ID
		if resetErr := ws.encFrag.Reset(sequence); resetErr == nil {
			fragment = ws.encFrag
		}
	}
	if fragment == nil {
		fragment, err = mp4.CreateFragment(sequence, i.Track.ID)
		if err != nil {
			return Part{}, fmt.Errorf("create part fragment: %w", err)
		}
		if ws != nil && ws.encFrag == nil && len(events) == 0 {
			ws.encFrag = fragment
		}
	}
	for _, event := range events {
		fragment.AddEmsg(eventBox(event))
	}
	fragment.AddFullSamples(samples)
	size := fragment.Size()
	if size > uint64(maxInt()) {
		return Part{}, unsupportedf(ReasonMalformed, "encoded part is too large")
	}
	var data []byte
	if ws != nil {
		if cap(ws.encodeBuf) < int(size) {
			ws.encodeBuf = make([]byte, int(size))
		}
		data = ws.encodeBuf[:int(size)]
	} else {
		data = make([]byte, int(size))
	}
	sw := bits.NewFixedSliceWriterFromSlice(data)
	if err := fragment.EncodeSW(sw); err != nil {
		return Part{}, fmt.Errorf("encode part fragment: %w", err)
	}
	if accErr := sw.AccError(); accErr != nil {
		return Part{}, fmt.Errorf("encode part fragment: %w", accErr)
	}
	seqOffset := int64(20)
	if len(events) > 0 || len(data) < 24 || binary.BigEndian.Uint32(data[12:16]) != fourccMfhd {
		seqOffset = findPartSequenceOffset(data)
	}
	independent := i.Track.Kind != KindVideo || samples[0].IsSync()
	return Part{
		Data:           data,
		BaseTime:       samples[0].DecodeTime,
		Duration:       duration,
		Independent:    independent,
		Events:         cloneEvents(events),
		SequenceOffset: seqOffset,
	}, nil
}

func findPartSequenceOffset(data []byte) int64 {
	end := int64(len(data))
	for offset := int64(0); offset+8 <= end; {
		typ, payload, boxEnd, ok := scanPartBox(data, offset, end)
		if !ok {
			return 0
		}
		if typ == "moof" {
			for child := payload; child+8 <= boxEnd; {
				childType, childPayload, childEnd, childOK := scanPartBox(data, child, boxEnd)
				if !childOK {
					return 0
				}
				if childType == "mfhd" {
					if childEnd-childPayload < 8 {
						return 0
					}
					return childPayload + 4
				}
				child = childEnd
			}
		}
		offset = boxEnd
	}
	return 0
}

func scanPartBox(data []byte, offset, limit int64) (string, int64, int64, bool) {
	if limit-offset < 8 {
		return "", 0, 0, false
	}
	size := uint64(binary.BigEndian.Uint32(data[offset : offset+4]))
	headerSize := int64(8)
	switch size {
	case 1:
		if limit-offset < 16 {
			return "", 0, 0, false
		}
		size = binary.BigEndian.Uint64(data[offset+8 : offset+16])
		headerSize = 16
	case 0:
		size = uint64(limit - offset)
	}
	if size < uint64(headerSize) || size > uint64(limit-offset) {
		return "", 0, 0, false
	}
	return string(data[offset+4 : offset+8]), offset + headerSize, offset + int64(size), true
}

func eventsByFragment(segment *mp4.MediaSegment) [][]EventMessage {
	grouped := make([][]EventMessage, len(segment.Fragments))
	for fragmentIndex, fragment := range segment.Fragments {
		seenMdat := false
		for _, child := range fragment.Children {
			switch box := child.(type) {
			case *mp4.MdatBox:
				seenMdat = true
			case *mp4.EmsgBox:
				target := fragmentIndex
				if seenMdat && fragmentIndex+1 < len(segment.Fragments) {
					target++
				}
				grouped[target] = append(grouped[target], eventMessage(box))
			}
		}
	}
	return grouped
}

func eventBox(event EventMessage) *mp4.EmsgBox {
	return &mp4.EmsgBox{
		Version:               event.Version,
		TimeScale:             event.Timescale,
		PresentationTimeDelta: event.PresentationTimeDelta,
		PresentationTime:      event.PresentationTime,
		EventDuration:         event.EventDuration,
		ID:                    event.ID,
		SchemeIDURI:           event.SchemeIDURI,
		Value:                 event.Value,
		MessageData:           bytes.Clone(event.MessageData),
	}
}

func cloneEvents(events []EventMessage) []EventMessage {
	if len(events) == 0 {
		return nil
	}
	cloned := make([]EventMessage, len(events))
	copy(cloned, events)
	for index := range cloned {
		cloned[index].MessageData = bytes.Clone(events[index].MessageData)
	}
	return cloned
}

func maxInt() int {
	return int(^uint(0) >> 1)
}
