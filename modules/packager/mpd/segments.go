package mpd

import (
	"errors"
	"fmt"
	"math"
	"time"
)

const maxTimelineExpansion = 100000

var ErrExpansionLimit = errors.New("segment expansion limit exceeded")
var ErrAddressingOverflow = errors.New("segment addressing overflow")

type expansionBudget struct{ remaining uint64 }

func (b *expansionBudget) take(count uint64) error {
	if count > b.remaining {
		return ErrExpansionLimit
	}
	b.remaining -= count
	return nil
}

func checkedAdd(a, b uint64) (uint64, error) {
	if b > math.MaxUint64-a {
		return 0, ErrAddressingOverflow
	}
	return a + b, nil
}

func checkedMul(a, b uint64) (uint64, error) {
	if a != 0 && b > math.MaxUint64/a {
		return 0, ErrAddressingOverflow
	}
	return a * b, nil
}

func addressingError(repID, operation string, err error) error {
	return fmt.Errorf("representation %s: %s: %w", repID, operation, err)
}

func (p *Presentation) AvailableSegments(periodIdx int, rep Representation, now time.Time) ([]Segment, error) {
	segs, _, _, err := p.availableSegmentsFiltered(periodIdx, rep, now, 0, false)
	return segs, err
}

func (p *Presentation) AvailableSegmentsAfter(periodIdx int, rep Representation, now time.Time, afterTime uint64) ([]Segment, uint64, bool, error) {
	return p.availableSegmentsFiltered(periodIdx, rep, now, afterTime, true)
}

func (p *Presentation) availableSegmentsFiltered(periodIdx int, rep Representation, now time.Time, afterTime uint64, filterAfter bool) ([]Segment, uint64, bool, error) {
	if periodIdx < 0 || periodIdx >= len(p.Periods) {
		return nil, 0, false, fmt.Errorf("period index %d out of range", periodIdx)
	}
	period := p.Periods[periodIdx]
	addr := rep.Addressing
	if addr.Timescale == 0 {
		return nil, 0, false, fmt.Errorf("representation %s has zero timescale", rep.ID)
	}
	edge, bounded, err := p.liveEdgeTicks(period, addr, now)
	if err != nil {
		return nil, 0, false, addressingError(rep.ID, "presentationTimeOffset+ticks", err)
	}
	horizon := uint64(math.MaxUint64)
	if bounded {
		horizon = edge
	} else {
		end, endErr := p.staticEndTicks(period, addr)
		if endErr != nil {
			return nil, 0, false, addressingError(rep.ID, "presentationTimeOffset+ticks", endErr)
		}
		if end > 0 {
			horizon = end
		}
	}
	budget := expansionBudget{remaining: maxTimelineExpansion}
	var segs []Segment
	var newest uint64
	var hasAny bool
	var timelineCutoff uint64
	var hasTimelineCutoff bool
	switch addr.Mode {
	case AddressingTemplateTimeline:
		timelineCutoff, hasTimelineCutoff = timeShiftCutoff(edge, p.TimeShiftBufferDepth, addr.Timescale, bounded)
		segs, newest, hasAny, err = timelineSegments(rep, horizon, timelineCutoff, hasTimelineCutoff, afterTime, filterAfter, &budget)
	case AddressingTemplateDuration:
		timelineCutoff, hasTimelineCutoff = timeShiftCutoff(edge, p.TimeShiftBufferDepth, addr.Timescale, bounded)
		segs, newest, hasAny, err = durationSegments(rep, horizon, timelineCutoff, hasTimelineCutoff, afterTime, filterAfter, &budget)
	case AddressingList:
		var listCutoff uint64
		var hasListCutoff bool
		if bounded {
			listCutoff, hasListCutoff = timeShiftCutoff(edge, p.TimeShiftBufferDepth, addr.Timescale, true)
		}
		segs, newest, hasAny, err = listSegments(rep, listCutoff, hasListCutoff, afterTime, filterAfter, &budget)
	default:
		return nil, 0, false, fmt.Errorf("addressing mode %s is not supported", addr.Mode)
	}
	if err != nil {
		return nil, 0, false, err
	}
	return segs, newest, hasAny, nil
}

func (p *Presentation) liveEdgeTicks(period Period, addr Addressing, now time.Time) (uint64, bool, error) {
	if !p.Dynamic || p.AvailabilityStartTime.IsZero() {
		return 0, false, nil
	}
	elapsed := now.Sub(p.AvailabilityStartTime) - period.Start
	if elapsed <= 0 {
		return addr.PresentationTimeOffset, true, nil
	}
	ticks := float64(elapsed) / float64(time.Second) * float64(addr.Timescale)
	if ticks < 0 || ticks > math.MaxUint64 {
		return 0, true, ErrAddressingOverflow
	}
	edge, err := checkedAdd(uint64(ticks), addr.PresentationTimeOffset)
	return edge, true, err
}

func (p *Presentation) staticEndTicks(period Period, addr Addressing) (uint64, error) {
	d := period.Duration
	if d == 0 {
		d = p.MediaPresentationDuration
	}
	if d <= 0 {
		return 0, nil
	}
	ticks := float64(d) / float64(time.Second) * float64(addr.Timescale)
	if ticks > math.MaxUint64 {
		return 0, ErrAddressingOverflow
	}
	return checkedAdd(uint64(ticks), addr.PresentationTimeOffset)
}

func timeShiftCutoff(edge uint64, depth time.Duration, timescale uint64, bounded bool) (uint64, bool) {
	if !bounded || depth <= 0 {
		return 0, false
	}
	depthTicks := uint64(float64(depth) / float64(time.Second) * float64(timescale))
	if depthTicks >= edge {
		return 0, false
	}
	return edge - depthTicks, true
}

func timelineSegments(rep Representation, horizon, cutoff uint64, hasCutoff bool, afterTime uint64, filterAfter bool, budget *expansionBudget) ([]Segment, uint64, bool, error) {
	addr := rep.Addressing
	var out []Segment
	var newest uint64
	var hasAny bool
	number := addr.StartNumber
	for entryIndex, e := range addr.Timeline {
		if e.Repeat >= 0 {
			if e.Repeat == math.MaxInt64 {
				return nil, 0, false, addressingError(rep.ID, "repeat+1", ErrAddressingOverflow)
			}
			count, err := checkedAdd(uint64(e.Repeat), 1)
			if err != nil {
				return nil, 0, false, addressingError(rep.ID, "repeat+1", err)
			}
			startIndex := uint64(0)
			expansionCount := count
			publishedCount := count
			if e.Duration > 0 && horizon != math.MaxUint64 {
				publishedCount = publishedTimelineSegments(e, count, horizon)
			}
			if hasCutoff && e.Duration > 0 {
				startIndex = expiredTimelineSegments(e, count, cutoff)
				expansionCount = publishedCount - startIndex
			} else if filterAfter && e.Duration > 0 && horizon != math.MaxUint64 {
				expansionCount = publishedCount
			}
			if err = budget.take(expansionCount); err != nil {
				return nil, 0, false, addressingError(rep.ID, "timeline expansion", err)
			}
			if filterAfter && e.Duration > 0 && horizon != math.MaxUint64 {
				if expansionCount > 0 {
					lastIdx := publishedCount - 1
					lastOff, mulErr := checkedMul(lastIdx, e.Duration)
					if mulErr != nil {
						return nil, 0, false, addressingError(rep.ID, "index*duration", mulErr)
					}
					lastT, addErr := checkedAdd(e.Time, lastOff)
					if addErr != nil {
						return nil, 0, false, addressingError(rep.ID, "time+index*duration", addErr)
					}
					if _, endErr := checkedAdd(lastT, e.Duration); endErr != nil {
						return nil, 0, false, addressingError(rep.ID, "time+duration", endErr)
					}
					hasAny = true
					newest = lastT
					if afterTime >= e.Time {
						skipIdx := (afterTime-e.Time)/e.Duration + 1
						if skipIdx > publishedCount {
							skipIdx = publishedCount
						}
						if skipIdx > startIndex {
							startIndex = skipIdx
						}
					}
					if startIndex >= publishedCount {
						hasFollowing := publishedCount < count || entryIndex+1 < len(addr.Timeline)
						number, err = advanceSegmentNumber(number, count, hasFollowing)
						if err != nil && entryIndex+1 < len(addr.Timeline) {
							return nil, 0, false, addressingError(rep.ID, "startNumber+index", err)
						}
						if publishedCount < count {
							return out, newest, hasAny, nil
						}
						continue
					}
				}
			}
			if !filterAfter && hasCutoff && out == nil && expansionCount > 0 {
				out = make([]Segment, 0, int(expansionCount))
			}
			if startIndex > 0 {
				hasFollowing := startIndex < count || entryIndex+1 < len(addr.Timeline)
				number, err = advanceSegmentNumber(number, startIndex, hasFollowing)
				if err != nil {
					return nil, 0, false, addressingError(rep.ID, "startNumber+index", err)
				}
			}
			for i := startIndex; i < count; i++ {
				offset, mulErr := checkedMul(i, e.Duration)
				if mulErr != nil {
					return nil, 0, false, addressingError(rep.ID, "index*duration", mulErr)
				}
				t, addErr := checkedAdd(e.Time, offset)
				if addErr != nil {
					return nil, 0, false, addressingError(rep.ID, "time+index*duration", addErr)
				}
				end, endErr := checkedAdd(t, e.Duration)
				if endErr != nil {
					return nil, 0, false, addressingError(rep.ID, "time+duration", endErr)
				}
				if end > horizon {
					return out, newest, hasAny, nil
				}
				if !hasCutoff || end > cutoff {
					hasAny = true
					newest = t
					if !filterAfter || t > afterTime {
						out = append(out, makeSegment(rep, number, t, e.Duration))
					}
				}
				number, addErr = checkedAdd(number, 1)
				if addErr != nil && (i+1 < count || entryIndex+1 < len(addr.Timeline)) {
					return nil, 0, false, addressingError(rep.ID, "startNumber+index", addErr)
				}
			}
			continue
		}
		if horizon == math.MaxUint64 {
			return nil, 0, false, fmt.Errorf("representation %s: @r=-1 without a live edge or period duration", rep.ID)
		}
		startIndex := uint64(0)
		if hasCutoff && e.Duration > 0 {
			startIndex = expiredTimelineSegments(e, math.MaxUint64, cutoff)
			publishedCount := publishedTimelineSegments(e, math.MaxUint64, horizon)
			expansionCount := publishedCount - startIndex
			if err := budget.take(expansionCount); err != nil {
				return nil, 0, false, addressingError(rep.ID, "timeline expansion", err)
			}
			if filterAfter && expansionCount > 0 {
				lastIdx := publishedCount - 1
				if lastOff, mulErr := checkedMul(lastIdx, e.Duration); mulErr == nil {
					if lastT, addErr := checkedAdd(e.Time, lastOff); addErr == nil {
						hasAny = true
						newest = lastT
					}
				}
				if afterTime >= e.Time {
					skipIdx := (afterTime-e.Time)/e.Duration + 1
					if skipIdx > publishedCount {
						skipIdx = publishedCount
					}
					if skipIdx > startIndex {
						startIndex = skipIdx
					}
				}
			}
			if !filterAfter && out == nil && expansionCount > 0 {
				out = make([]Segment, 0, int(expansionCount))
			}
			var err error
			number, err = advanceSegmentNumber(number, startIndex, true)
			if err != nil {
				return nil, 0, false, addressingError(rep.ID, "startNumber+index", err)
			}
		}
		for i := startIndex; ; i++ {
			offset, err := checkedMul(i, e.Duration)
			if err != nil {
				return nil, 0, false, addressingError(rep.ID, "index*duration", err)
			}
			t, err := checkedAdd(e.Time, offset)
			if err != nil {
				return nil, 0, false, addressingError(rep.ID, "time+index*duration", err)
			}
			end, err := checkedAdd(t, e.Duration)
			if err != nil {
				return nil, 0, false, addressingError(rep.ID, "time+duration", err)
			}
			if end > horizon {
				break
			}
			if !hasCutoff || e.Duration == 0 {
				if err = budget.take(1); err != nil {
					return nil, 0, false, addressingError(rep.ID, "timeline expansion", err)
				}
			}
			if !hasCutoff || end > cutoff {
				hasAny = true
				newest = t
				if !filterAfter || t > afterTime {
					out = append(out, makeSegment(rep, number, t, e.Duration))
				}
			}
			number, err = checkedAdd(number, 1)
			if err != nil {
				return nil, 0, false, addressingError(rep.ID, "startNumber+index", err)
			}
		}
	}
	return out, newest, hasAny, nil
}

func expiredTimelineSegments(entry TimelineEntry, count, cutoff uint64) uint64 {
	if cutoff <= entry.Time {
		return 0
	}
	expired := (cutoff - entry.Time) / entry.Duration
	if expired > count {
		return count
	}
	return expired
}

func publishedTimelineSegments(entry TimelineEntry, count, horizon uint64) uint64 {
	if horizon <= entry.Time {
		return 0
	}
	published := (horizon - entry.Time) / entry.Duration
	if published > count {
		return count
	}
	return published
}

func advanceSegmentNumber(number, count uint64, hasFollowing bool) (uint64, error) {
	advanced, err := checkedAdd(number, count)
	if err == nil {
		return advanced, nil
	}
	if !hasFollowing && number > 0 && count == math.MaxUint64-number+1 {
		return 0, nil
	}
	return 0, err
}

func durationSegments(rep Representation, horizon, cutoff uint64, hasCutoff bool, afterTime uint64, filterAfter bool, budget *expansionBudget) ([]Segment, uint64, bool, error) {
	addr := rep.Addressing
	if addr.Duration == 0 {
		return nil, 0, false, fmt.Errorf("representation %s: template without @duration", rep.ID)
	}
	if horizon == math.MaxUint64 {
		return nil, 0, false, fmt.Errorf("representation %s: @duration addressing without a live edge or period duration", rep.ID)
	}
	if horizon <= addr.PresentationTimeOffset {
		return nil, 0, false, nil
	}
	count := (horizon - addr.PresentationTimeOffset) / addr.Duration
	if count == 0 {
		return nil, 0, false, nil
	}
	startIndex := uint64(0)
	if hasCutoff && cutoff > addr.PresentationTimeOffset {
		expired := (cutoff - addr.PresentationTimeOffset) / addr.Duration
		if expired > count {
			startIndex = count
		} else {
			startIndex = expired
		}
	}
	expansionCount := count - startIndex
	if err := budget.take(expansionCount); err != nil {
		return nil, 0, false, addressingError(rep.ID, "duration expansion", err)
	}
	if _, err := advanceSegmentNumber(addr.StartNumber, startIndex, startIndex < count); err != nil {
		return nil, 0, false, addressingError(rep.ID, "startNumber+index", err)
	}
	if _, err := checkedAdd(addr.StartNumber, count-1); err != nil {
		return nil, 0, false, addressingError(rep.ID, "startNumber+index", err)
	}
	if expansionCount == 0 {
		return nil, 0, false, nil
	}
	var out []Segment
	if !filterAfter {
		out = make([]Segment, 0, int(expansionCount))
	}
	var newest uint64
	var hasAny bool
	loopStart := startIndex
	if filterAfter && expansionCount > 0 {
		lastIdx := count - 1
		lastOff, mulErr := checkedMul(lastIdx, addr.Duration)
		if mulErr != nil {
			return nil, 0, false, addressingError(rep.ID, "index*duration", mulErr)
		}
		lastT, addErr := checkedAdd(addr.PresentationTimeOffset, lastOff)
		if addErr != nil {
			return nil, 0, false, addressingError(rep.ID, "presentationTimeOffset+ticks", addErr)
		}
		hasAny = true
		newest = lastT
		if afterTime >= addr.PresentationTimeOffset {
			skipIdx := (afterTime-addr.PresentationTimeOffset)/addr.Duration + 1
			if skipIdx > count {
				skipIdx = count
			}
			if skipIdx > loopStart {
				loopStart = skipIdx
			}
		}
	}
	for i := loopStart; i < count; i++ {
		offset, err := checkedMul(i, addr.Duration)
		if err != nil {
			return nil, 0, false, addressingError(rep.ID, "index*duration", err)
		}
		t, err := checkedAdd(addr.PresentationTimeOffset, offset)
		if err != nil {
			return nil, 0, false, addressingError(rep.ID, "presentationTimeOffset+ticks", err)
		}
		end, endErr := checkedAdd(t, addr.Duration)
		if hasCutoff && endErr == nil && end <= cutoff {
			continue
		}
		hasAny = true
		newest = t
		if !filterAfter || t > afterTime {
			number := addr.StartNumber + i
			out = append(out, makeSegment(rep, number, t, addr.Duration))
		}
	}
	return out, newest, hasAny, nil
}

func listSegments(rep Representation, cutoff uint64, hasCutoff bool, afterTime uint64, filterAfter bool, budget *expansionBudget) ([]Segment, uint64, bool, error) {
	addr := rep.Addressing
	if err := budget.take(uint64(len(addr.List))); err != nil {
		return nil, 0, false, addressingError(rep.ID, "list expansion", err)
	}
	var out []Segment
	if !filterAfter {
		out = make([]Segment, 0, len(addr.List))
	}
	var newest uint64
	var hasAny bool
	for i, u := range addr.List {
		index := uint64(i)
		number, err := checkedAdd(addr.StartNumber, index)
		if err != nil {
			return nil, 0, false, addressingError(rep.ID, "startNumber+index", err)
		}
		offset, err := checkedMul(index, addr.Duration)
		if err != nil {
			return nil, 0, false, addressingError(rep.ID, "index*duration", err)
		}
		segmentTime, err := checkedAdd(addr.PresentationTimeOffset, offset)
		if err != nil {
			return nil, 0, false, addressingError(rep.ID, "presentationTimeOffset+ticks", err)
		}
		end, endErr := checkedAdd(segmentTime, addr.Duration)
		if hasCutoff && endErr == nil && end <= cutoff {
			continue
		}
		hasAny = true
		newest = segmentTime
		if !filterAfter || segmentTime > afterTime {
			out = append(out, Segment{Number: number, Time: segmentTime, Duration: addr.Duration, URL: u})
		}
	}
	return out, newest, hasAny, nil
}

func makeSegment(rep Representation, number, t, dur uint64) Segment {
	addr := rep.Addressing
	return Segment{Number: number, Time: t, Duration: dur, URL: expandIdentifiers(addr.Media, rep.ID, rep.Bandwidth, number, t)}
}
