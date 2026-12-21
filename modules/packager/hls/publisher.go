package hls

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/babywbx/kiln/modules/filecache"
	"github.com/babywbx/kiln/modules/timedmeta"
)

type Kind string

const (
	KindVideo    Kind = "video"
	KindAudio    Kind = "audio"
	KindSubtitle Kind = "subtitle"
)

type Track struct {
	Name string
	Kind Kind

	Label     string
	Codec     string
	Bandwidth int
	Width     int
	Height    int
	FrameRate float64
	Channels  int
	Lang      string
	Default   bool
	Forced    bool
}

type Config struct {
	Dir string

	PlaylistSize int

	Grace time.Duration

	Static bool
	LLHLS  bool

	PartTarget time.Duration

	MaxSegmentDuration time.Duration
	Now                func() time.Time
}

type Publication struct {
	Track         string
	Seq           uint64
	Duration      float64
	At            time.Time
	Discontinuity bool
	DateRanges    []timedmeta.DateRange
}

type PartPublication struct {
	Track       string
	MSN         uint64
	Part        uint64
	Duration    float64
	Independent bool
}

type PlaylistOptions struct {
	Skip bool
}

type PlaylistRequest struct {
	PlaylistOptions
	AfterRevision uint64
	MSN           *uint64
	Part          *uint64
}

type PlaylistView struct {
	Body     []byte
	Revision uint64
}

var (
	ErrPlaylistRequestAhead = errors.New("hls: playlist request is too far ahead")
	ErrPartWithoutMSN       = errors.New("hls: part request requires an MSN")
)

type partialSegment struct {
	Name        string
	MSN         uint64
	Index       uint64
	Duration    float64
	Independent bool
}

type segment struct {
	Name          string
	Seq           uint64
	MSN           uint64
	Duration      float64
	At            time.Time
	Discontinuity bool
	DateRanges    []timedmeta.DateRange

	InitName  string
	Parts     []partialSegment
	expiresAt time.Time
}

type track struct {
	Track
	initName              string
	initAssets            map[string]struct{}
	initCount             int
	initReady             bool
	segments              []segment
	tombstones            []segment
	mediaSequence         uint64
	discontinuitySequence uint64

	frontier    uint64
	hasFrontier bool
	complete    bool
	parts       []partialSegment
	hint        partialSegment
	hasHint     bool
	partTarget  float64

	encodedSegments int
	encodedTarget   int
	encodedEnd      bool
	staticDirty     bool

	target int
}

func (t *track) setTarget(hint int, dur float64) {
	need := ceilSeconds(dur)
	if t.target == 0 {
		t.target = max(hint, need)
		return
	}
	t.target = max(t.target, need)
}

func ceilSeconds(d float64) int {
	if d <= 0 {
		return 1
	}
	return int(math.Ceil(d - 0.001))
}

func (t *track) playlistName() string { return t.Name + ".m3u8" }

func segmentName(track string, seq uint64) string {
	return formatTrackSeqName(track, seq, ".m4s")
}

func subtitleSegmentName(track string, seq uint64) string {
	return formatTrackSeqName(track, seq, ".vtt")
}

func formatTrackSeqName(track string, seq uint64, ext string) string {
	var buf [96]byte
	b := buf[:0]
	if need := len(track) + 1 + 20 + len(ext); need > len(buf) {
		b = make([]byte, 0, need)
	}
	b = append(b, track...)
	b = append(b, '-')
	b = appendZeroPaddedUint(b, seq, 6)
	b = append(b, ext...)
	return string(b)
}

func partName(track string, msn, part uint64) string {
	var buf [112]byte
	b := buf[:0]
	if need := len(track) + 52; need > len(buf) {
		b = make([]byte, 0, need)
	}
	b = append(b, track...)
	b = append(b, "-part-"...)
	b = appendZeroPaddedUint(b, msn, 6)
	b = append(b, '-')
	b = appendZeroPaddedUint(b, part, 3)
	b = append(b, ".m4s"...)
	return string(b)
}

func appendZeroPaddedUint(dst []byte, v uint64, width int) []byte {
	var digits [20]byte
	num := strconv.AppendUint(digits[:0], v, 10)
	for pad := width - len(num); pad > 0; pad-- {
		dst = append(dst, '0')
	}
	return append(dst, num...)
}

func (t *track) nextMSN() uint64 {
	return t.mediaSequence + uint64(len(t.segments))
}

func (t *track) hasParts() bool {
	if len(t.parts) > 0 {
		return true
	}
	for _, s := range t.segments {
		if len(s.Parts) > 0 {
			return true
		}
	}
	return false
}

type playlistEncoder struct {
	media  func(*track, bool) []byte
	master func([]*track, bool) []byte
}

type assetRemoval struct {
	name           string
	retryInitTrack string
}

type assetRemovals struct {
	inline   [4]assetRemoval
	overflow []assetRemoval
	count    int
}

func (r *assetRemovals) add(removal assetRemoval) {
	if r.count < len(r.inline) {
		r.inline[r.count] = removal
	} else {
		r.overflow = append(r.overflow, removal)
	}
	r.count++
}

func (r *assetRemovals) at(index int) assetRemoval {
	if index < len(r.inline) {
		return r.inline[index]
	}
	return r.overflow[index-len(r.inline)]
}

type publishedAsset struct {
	path    string
	size    int64
	modTime time.Time
}

var stageWriterPool = sync.Pool{
	New: func() any {
		return bufio.NewWriterSize(nil, 64<<10)
	},
}

type countingWriter struct {
	w io.Writer
	n int64
}

func (cw *countingWriter) Write(p []byte) (int, error) {
	written, err := cw.w.Write(p)
	cw.n += int64(written)
	return written, err
}

type Publisher struct {
	cfg            Config
	now            func() time.Time
	removeFile     func(string) error
	dropAfterWrite func(*os.File) error

	stagedMu    sync.Mutex
	stagedSizes map[string]int64

	mu            sync.RWMutex
	order         []string
	tracks        map[string]*track
	playlists     map[string][]byte
	revisions     map[string]uint64
	assets        map[string]publishedAsset
	cacheBytes    int64
	dateRanges    map[string]timedmeta.DateRange
	playable      bool
	encoder       playlistEncoder
	skipMu        sync.RWMutex
	skipPlaylists map[string]cachedSkipView

	changeMu sync.Mutex
	changed  chan struct{}
}

type cachedSkipView struct {
	revision uint64
	body     []byte
}

func New(cfg Config) (*Publisher, error) {
	if cfg.Dir == "" {
		return nil, fmt.Errorf("hls: no output directory")
	}
	if cfg.PlaylistSize <= 0 {
		cfg.PlaylistSize = 8
	}
	if cfg.Grace <= 0 {
		cfg.Grace = 30 * time.Second
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.LLHLS && cfg.PartTarget <= 0 {
		cfg.PartTarget = 500 * time.Millisecond
	}
	if err := os.MkdirAll(cfg.Dir, 0o750); err != nil {
		return nil, fmt.Errorf("hls: create output dir: %w", err)
	}
	return &Publisher{
		cfg:            cfg,
		now:            cfg.Now,
		removeFile:     os.Remove,
		dropAfterWrite: filecache.DropAfterWrite,
		stagedSizes:    map[string]int64{},
		tracks:         map[string]*track{},
		playlists:      map[string][]byte{},
		revisions:      map[string]uint64{},
		assets:         map[string]publishedAsset{},
		dateRanges:     map[string]timedmeta.DateRange{},
		skipPlaylists:  map[string]cachedSkipView{},
		encoder: playlistEncoder{
			media:  mediaPlaylist,
			master: masterPlaylist,
		},
	}, nil
}

func (p *Publisher) AddTrack(t Track) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if t.Name == "" {
		return fmt.Errorf("hls: track without a name")
	}
	if _, ok := p.tracks[t.Name]; ok {
		return fmt.Errorf("hls: track %s already exists", t.Name)
	}
	if p.playable {
		return fmt.Errorf("hls: cannot add track %s after publishing", t.Name)
	}
	partTarget := 0.0
	if p.cfg.LLHLS {
		partTarget = p.cfg.PartTarget.Seconds()
	}
	p.tracks[t.Name] = &track{Track: t, initAssets: map[string]struct{}{}, partTarget: partTarget}
	p.order = append(p.order, t.Name)
	return nil
}

func (p *Publisher) PublishInit(name string, data []byte) error {
	p.mu.Lock()
	var removals assetRemovals
	defer func() {
		p.mu.Unlock()
		p.removeAssets(removals)
	}()
	t, ok := p.tracks[name]
	if !ok {
		return fmt.Errorf("hls: unknown track %s", name)
	}
	assetName := t.Name + "-init.mp4"
	if t.initCount > 0 {
		assetName = fmt.Sprintf("%s-init-%d.mp4", t.Name, t.initCount+1)
	}
	if err := p.writeAsset(assetName, data); err != nil {
		return err
	}
	t.initName = assetName
	t.initAssets[assetName] = struct{}{}
	t.initCount++
	t.initReady = true
	removals = p.reap(t)
	return nil
}

func (p *Publisher) PublishSegment(pub Publication, data []byte) error {
	staged, err := p.Stage(data)
	if err != nil {
		return err
	}
	return p.PublishStaged(pub, staged)
}

func (p *Publisher) PublishPart(pub PartPublication, data []byte) error {
	staged, err := p.Stage(data)
	if err != nil {
		return err
	}
	return p.PublishPartStaged(pub, staged)
}

func (p *Publisher) PublishPartStaged(pub PartPublication, staged string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	t, ok := p.tracks[pub.Track]
	if !ok {
		p.Discard(staged)
		return fmt.Errorf("hls: unknown track %s", pub.Track)
	}
	if !p.cfg.LLHLS {
		p.Discard(staged)
		return fmt.Errorf("hls: partial segments are disabled")
	}
	if !t.initReady {
		p.Discard(staged)
		return fmt.Errorf("hls: track %s has no init segment", pub.Track)
	}
	if pub.Duration <= 0 {
		p.Discard(staged)
		return fmt.Errorf("hls: track %s part %d has zero duration", pub.Track, pub.Part)
	}
	wantMSN := t.nextMSN()
	if pub.MSN < wantMSN {
		p.Discard(staged)
		return nil
	}
	if pub.MSN > wantMSN {
		p.Discard(staged)
		return fmt.Errorf("hls: part MSN %d is ahead of next MSN %d", pub.MSN, wantMSN)
	}
	wantPart := uint64(len(t.parts))
	if pub.Part < wantPart {
		p.Discard(staged)
		return nil
	}
	if pub.Part > wantPart {
		p.Discard(staged)
		return fmt.Errorf("hls: part %d is ahead of next part %d", pub.Part, wantPart)
	}

	file := partName(pub.Track, pub.MSN, pub.Part)
	if err := p.moveIntoPlace(file, staged); err != nil {
		return err
	}
	part := partialSegment{
		Name:        file,
		MSN:         pub.MSN,
		Index:       pub.Part,
		Duration:    pub.Duration,
		Independent: pub.Independent,
	}
	t.parts = append(t.parts, part)
	if pub.Duration > t.partTarget {
		t.partTarget = pub.Duration
	}
	p.setHint(t, pub.MSN, pub.Part+1)
	p.refresh(t)
	p.signalChange()
	return nil
}

func (p *Publisher) PublishStaged(pub Publication, staged string) error {
	p.mu.Lock()
	var removals assetRemovals
	defer func() {
		p.mu.Unlock()
		p.removeAssets(removals)
	}()
	t, ok := p.tracks[pub.Track]
	if !ok {
		p.Discard(staged)
		return fmt.Errorf("hls: unknown track %s", pub.Track)
	}
	if !t.initReady && t.Kind != KindSubtitle {
		p.Discard(staged)
		return fmt.Errorf("hls: track %s has no init segment", pub.Track)
	}
	if t.hasFrontier && pub.Seq <= t.frontier {
		p.Discard(staged)
		return nil
	}
	if pub.Duration <= 0 {
		p.Discard(staged)
		return fmt.Errorf("hls: track %s segment %d has zero duration", pub.Track, pub.Seq)
	}

	file := segmentName(pub.Track, pub.Seq)
	if t.Kind == KindSubtitle {
		file = subtitleSegmentName(pub.Track, pub.Seq)
	}
	if err := p.moveIntoPlace(file, staged); err != nil {
		return err
	}
	var hint int
	if p.cfg.MaxSegmentDuration > 0 {
		hint = ceilSeconds(p.cfg.MaxSegmentDuration.Seconds())
	}
	t.setTarget(hint, pub.Duration)
	msn := t.nextMSN()
	parts := t.parts
	t.parts = nil
	t.segments = append(t.segments, segment{
		Name:          file,
		Seq:           pub.Seq,
		MSN:           msn,
		Duration:      pub.Duration,
		At:            pub.At,
		Discontinuity: pub.Discontinuity,
		InitName:      t.initName,
		Parts:         parts,
	})
	if t.Kind == KindVideo {
		p.ensureTrackDateRanges(t)
	}
	metadataChanged := p.applyDateRanges(pub.DateRanges)
	t.frontier = pub.Seq
	t.hasFrontier = true
	removals = p.slide(t)
	if t.Kind == KindVideo {
		p.ensureTrackDateRanges(t)
		p.pruneDateRanges()
	}
	if t.hasParts() {
		p.setHint(t, t.nextMSN(), 0)
	} else {
		t.hint = partialSegment{}
		t.hasHint = false
	}
	p.refresh(t)
	if p.playable {
		for _, changed := range metadataChanged {
			if changed != t {
				p.refreshMedia(changed)
			}
		}
	}
	p.signalChange()
	return nil
}

func (p *Publisher) ensureTrackDateRanges(t *track) bool {
	if len(p.dateRanges) == 0 {
		return false
	}
	changed := false
	for _, dateRange := range sortedDateRanges(p.dateRanges) {
		if p.upsertTrackDateRange(t, dateRange) {
			changed = true
		}
	}
	return changed
}

func (p *Publisher) applyDateRanges(observations []timedmeta.DateRange) []*track {
	if len(observations) == 0 {
		return nil
	}
	changed := make(map[string]*track)
	for _, observation := range observations {
		if observation.ID == "" || observation.StartDate.IsZero() {
			continue
		}
		merged := timedmeta.MergeDateRange(p.dateRanges[observation.ID], observation)
		p.dateRanges[merged.ID] = merged
		for _, name := range p.order {
			t := p.tracks[name]
			if t.Kind != KindVideo {
				continue
			}
			if p.upsertTrackDateRange(t, merged) {
				changed[name] = t
			}
		}
	}
	result := make([]*track, 0, len(changed))
	for _, name := range p.order {
		if t, ok := changed[name]; ok {
			result = append(result, t)
		}
	}
	return result
}

func (p *Publisher) upsertTrackDateRange(t *track, dateRange timedmeta.DateRange) bool {
	for segmentIndex := range t.segments {
		for dateRangeIndex := range t.segments[segmentIndex].DateRanges {
			if t.segments[segmentIndex].DateRanges[dateRangeIndex].ID == dateRange.ID {
				if t.segments[segmentIndex].DateRanges[dateRangeIndex].Equal(dateRange) {
					return false
				}
				t.segments[segmentIndex].DateRanges[dateRangeIndex] = dateRange
				if segmentIndex < t.encodedSegments {
					t.staticDirty = true
				}
				return true
			}
		}
	}
	segmentIndex := dateRangeSegmentIndex(t.segments, dateRange)
	if segmentIndex < 0 {
		return false
	}
	t.segments[segmentIndex].DateRanges = append(t.segments[segmentIndex].DateRanges, dateRange)
	if segmentIndex < t.encodedSegments {
		t.staticDirty = true
	}
	return true
}

func dateRangeSegmentIndex(segments []segment, dateRange timedmeta.DateRange) int {
	if dateRange.StartDate.IsZero() {
		return -1
	}
	rangeEnd := dateRangeEnd(dateRange)
	for index, segment := range segments {
		if segment.At.IsZero() || segment.Duration <= 0 {
			continue
		}
		segmentEnd := segment.At.Add(time.Duration(segment.Duration * float64(time.Second)))
		if !dateRange.StartDate.Before(segment.At) && dateRange.StartDate.Before(segmentEnd) {
			return index
		}
		if dateRange.StartDate.Before(segment.At) && (rangeEnd == nil || rangeEnd.After(segment.At)) {
			return index
		}
	}
	return -1
}

func dateRangeEnd(dateRange timedmeta.DateRange) *time.Time {
	if dateRange.EndDate != nil {
		return dateRange.EndDate
	}
	if dateRange.Duration != nil && (dateRange.SCTE35In != "" || dateRange.SCTE35Cmd != "") {
		end := dateRange.StartDate.Add(*dateRange.Duration)
		return &end
	}
	return nil
}

func sortedDateRanges(ranges map[string]timedmeta.DateRange) []timedmeta.DateRange {
	result := make([]timedmeta.DateRange, 0, len(ranges))
	for _, dateRange := range ranges {
		result = append(result, dateRange)
	}
	sort.Slice(result, func(i, j int) bool {
		if result[i].StartDate.Equal(result[j].StartDate) {
			return result[i].ID < result[j].ID
		}
		return result[i].StartDate.Before(result[j].StartDate)
	})
	return result
}

func (p *Publisher) pruneDateRanges() {
	if len(p.dateRanges) == 0 {
		return
	}
	for id, dateRange := range p.dateRanges {
		end := dateRangeEnd(dateRange)
		if end == nil {
			continue
		}
		visible := false
		for _, name := range p.order {
			t := p.tracks[name]
			if t.Kind != KindVideo {
				continue
			}
			for _, segment := range t.segments {
				for _, attached := range segment.DateRanges {
					if attached.ID == id {
						visible = true
						break
					}
				}
				if visible {
					break
				}
			}
			if visible || len(t.segments) == 0 {
				visible = true
				break
			}
			last := t.segments[len(t.segments)-1]
			if last.At.IsZero() || !last.At.Add(time.Duration(last.Duration*float64(time.Second))).After(*end) {
				visible = true
				break
			}
		}
		if !visible {
			delete(p.dateRanges, id)
		}
	}
}

func (p *Publisher) setHint(t *track, msn, part uint64) {
	t.hint = partialSegment{
		Name:  partName(t.Name, msn, part),
		MSN:   msn,
		Index: part,
	}
	t.hasHint = true
}

func (p *Publisher) slide(t *track) assetRemovals {
	if p.cfg.Static {
		return assetRemovals{}
	}
	for len(t.segments) > p.cfg.PlaylistSize {
		gone := t.segments[0]
		t.segments[0] = segment{}
		t.segments = t.segments[1:]
		t.mediaSequence++
		if gone.Discontinuity {
			t.discontinuitySequence++
		}
		gone.expiresAt = p.now().Add(p.cfg.Grace)
		t.tombstones = append(t.tombstones, gone)
	}
	return p.reap(t)
}

func (p *Publisher) deleteAssetLocked(name string) {
	if asset, ok := p.assets[name]; ok {
		p.cacheBytes -= asset.size
		delete(p.assets, name)
	}
}

func (p *Publisher) reap(t *track) assetRemovals {
	now := p.now()
	var removals assetRemovals
	if len(t.tombstones) > 0 {
		kept := t.tombstones[:0]
		for _, s := range t.tombstones {
			if now.Before(s.expiresAt) {
				kept = append(kept, s)
				continue
			}
			p.deleteAssetLocked(s.Name)
			removals.add(assetRemoval{name: s.Name})
			for _, part := range s.Parts {
				p.deleteAssetLocked(part.Name)
				removals.add(assetRemoval{name: part.Name})
			}
		}
		clear(t.tombstones[len(kept):])
		t.tombstones = kept
	}

	if len(t.initAssets) == 0 {
		return removals
	}
	if len(t.initAssets) == 1 {
		if _, ok := t.initAssets[t.initName]; ok {
			return removals
		}
	}

	reachable := make(map[string]struct{}, len(t.initAssets))
	reachable[t.initName] = struct{}{}
	for _, s := range t.segments {
		reachable[s.InitName] = struct{}{}
	}
	for _, s := range t.tombstones {
		reachable[s.InitName] = struct{}{}
	}
	for name := range t.initAssets {
		if _, ok := reachable[name]; ok {
			continue
		}
		p.deleteAssetLocked(name)
		delete(t.initAssets, name)
		removals.add(assetRemoval{name: name, retryInitTrack: t.Name})
	}
	return removals
}

func (p *Publisher) removeAssets(removals assetRemovals) {
	var retries assetRemovals
	for index := range removals.count {
		removal := removals.at(index)
		err := p.removeFile(filepath.Join(p.cfg.Dir, removal.name))
		if err != nil && !os.IsNotExist(err) && removal.retryInitTrack != "" {
			retries.add(removal)
		}
	}
	if retries.count == 0 {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for index := range retries.count {
		retry := retries.at(index)
		if t := p.tracks[retry.retryInitTrack]; t != nil {
			t.initAssets[retry.name] = struct{}{}
		}
	}
}

func (p *Publisher) refresh(changed *track) {
	if p.playable {
		p.refreshMedia(changed)
		return
	}

	tracks := make([]*track, 0, len(p.order))
	for _, name := range p.order {
		t := p.tracks[name]
		tracks = append(tracks, t)
		if t.Kind != KindSubtitle && (!t.initReady || len(t.segments) == 0) {
			return
		}
	}
	p.playable = true
	for _, t := range tracks {
		p.refreshMedia(t)
	}
	p.refreshMaster(tracks)
}

func (p *Publisher) refreshMedia(t *track) {
	name := t.playlistName()
	var next []byte
	if p.cfg.Static && !t.hasParts() {
		next = p.appendStaticPlaylist(t, p.playlists[name])
	} else {
		next = p.encoder.media(t, t.complete)
	}
	if cur, ok := p.playlists[name]; ok && bytes.Equal(cur, next) {
		return
	}
	p.playlists[name] = next
	p.revisions[name]++
	p.skipMu.Lock()
	delete(p.skipPlaylists, name)
	p.skipMu.Unlock()
}

func (p *Publisher) appendStaticPlaylist(t *track, current []byte) []byte {
	if t.encodedSegments == 0 || t.encodedTarget != t.target || t.encodedSegments > len(t.segments) || t.staticDirty {
		next := p.encoder.media(t, t.complete)
		t.encodedSegments = len(t.segments)
		t.encodedTarget = t.target
		t.encodedEnd = t.complete
		t.staticDirty = false
		return next
	}

	next := current
	currentMap := t.segments[t.encodedSegments-1].InitName
	for i := t.encodedSegments; i < len(t.segments); i++ {
		next = appendMediaSegment(next, t.segments[i], false, &currentMap)
	}
	if t.complete && !t.encodedEnd {
		next = append(next, "#EXT-X-ENDLIST\n"...)
	}
	t.encodedSegments = len(t.segments)
	t.encodedTarget = t.target
	t.encodedEnd = t.complete
	return next
}

func (p *Publisher) Complete() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, name := range p.order {
		t := p.tracks[name]
		t.complete = true
		t.hint = partialSegment{}
		t.hasHint = false
		if p.playable {
			p.refreshMedia(t)
		}
	}
	p.signalChange()
}

func (p *Publisher) refreshMaster(tracks []*track) {
	next := p.encoder.master(tracks, true)
	if cur, ok := p.playlists[MasterName]; ok && bytes.Equal(cur, next) {
		return
	}
	p.playlists[MasterName] = next
	p.revisions[MasterName]++
}

func (p *Publisher) waitChan() <-chan struct{} {
	p.changeMu.Lock()
	ch := p.changed
	if ch == nil {
		ch = make(chan struct{})
		p.changed = ch
	}
	p.changeMu.Unlock()
	return ch
}

func (p *Publisher) signalChange() {
	p.changeMu.Lock()
	if p.changed != nil {
		close(p.changed)
		p.changed = nil
	}
	p.changeMu.Unlock()
}

func (p *Publisher) recordStagedSize(staged string, size int64) {
	p.stagedMu.Lock()
	p.stagedSizes[staged] = size
	p.stagedMu.Unlock()
}

func (p *Publisher) takeStagedSize(staged string) (int64, bool) {
	p.stagedMu.Lock()
	size, ok := p.stagedSizes[staged]
	if ok {
		delete(p.stagedSizes, staged)
	}
	p.stagedMu.Unlock()
	return size, ok
}

func (p *Publisher) Stage(data []byte) (string, error) {
	tmp, err := os.CreateTemp(p.cfg.Dir, ".tmp-*")
	if err != nil {
		return "", fmt.Errorf("hls: create temp asset: %w", err)
	}
	name := tmp.Name()
	completed := false
	defer func() {
		if !completed {
			_ = tmp.Close()
			_ = os.Remove(name)
		}
	}()
	n, err := tmp.Write(data)
	if err == nil && n != len(data) {
		err = io.ErrShortWrite
	}
	if err != nil {
		return "", fmt.Errorf("hls: stage asset: %w", err)
	}
	if err := p.dropAfterWrite(tmp); err != nil {
		return "", fmt.Errorf("hls: flush staged asset: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return "", fmt.Errorf("hls: close asset: %w", err)
	}
	completed = true
	p.recordStagedSize(name, int64(len(data)))
	return name, nil
}

func (p *Publisher) StageWrite(write func(io.Writer) error) (string, error) {
	tmp, err := os.CreateTemp(p.cfg.Dir, ".tmp-*")
	if err != nil {
		return "", fmt.Errorf("hls: create temp asset: %w", err)
	}
	name := tmp.Name()
	cw := countingWriter{w: tmp}
	bw, _ := stageWriterPool.Get().(*bufio.Writer)
	if bw == nil {
		bw = bufio.NewWriterSize(nil, 64<<10)
	}
	bw.Reset(&cw)
	completed := false
	defer func() {
		bw.Reset(nil)
		stageWriterPool.Put(bw)
		if !completed {
			_ = tmp.Close()
			_ = os.Remove(name)
		}
	}()
	if err := write(bw); err != nil {
		return "", fmt.Errorf("hls: stage asset: %w", err)
	}
	if err := bw.Flush(); err != nil {
		return "", fmt.Errorf("hls: stage asset: %w", err)
	}
	if err := p.dropAfterWrite(tmp); err != nil {
		return "", fmt.Errorf("hls: flush staged asset: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return "", fmt.Errorf("hls: close asset: %w", err)
	}
	completed = true
	p.recordStagedSize(name, cw.n)
	return name, nil
}

func (p *Publisher) Discard(staged string) {
	if staged != "" {
		p.takeStagedSize(staged)
		_ = os.Remove(staged)
	}
}

func (p *Publisher) writeAsset(name string, data []byte) error {
	staged, err := p.Stage(data)
	if err != nil {
		return err
	}
	return p.moveIntoPlace(name, staged)
}

func (p *Publisher) moveIntoPlace(name, staged string) error {
	size, haveSize := p.takeStagedSize(staged)
	final := filepath.Join(p.cfg.Dir, name)
	if err := os.Rename(staged, final); err != nil {
		_ = os.Remove(staged)
		return fmt.Errorf("hls: publish asset %s: %w", name, err)
	}
	modTime := p.now()
	if !haveSize {
		if st, err := os.Stat(final); err == nil {
			size = st.Size()
			modTime = st.ModTime()
		}
	}
	if prev, ok := p.assets[name]; ok {
		p.cacheBytes -= prev.size
	}
	p.assets[name] = publishedAsset{path: final, size: size, modTime: modTime}
	p.cacheBytes += size
	return nil
}

func (p *Publisher) Playable() bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.playable
}

func (p *Publisher) Playlist(name string) ([]byte, bool) {
	view, ok := p.PlaylistWithOptions(name, PlaylistOptions{})
	return view.Body, ok
}

func (p *Publisher) PlaylistWithOptions(name string, options PlaylistOptions) (PlaylistView, bool) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.playlistViewLocked(name, options)
}

func (p *Publisher) playlistViewLocked(name string, options PlaylistOptions) (PlaylistView, bool) {
	pl, ok := p.playlists[name]
	if !ok {
		return PlaylistView{}, false
	}
	rev := p.revisions[name]
	if options.Skip {
		if t := p.trackForPlaylistLocked(name); t != nil && !t.complete && t.hasParts() {
			p.skipMu.RLock()
			cached, hit := p.skipPlaylists[name]
			p.skipMu.RUnlock()
			if hit && cached.revision == rev {
				pl = cached.body
			} else {
				encoded := mediaPlaylistWithOptions(t, false, options)
				p.skipMu.Lock()
				p.skipPlaylists[name] = cachedSkipView{revision: rev, body: encoded}
				p.skipMu.Unlock()
				pl = encoded
			}
		}
	}
	return PlaylistView{Body: pl, Revision: rev}, true
}

func (p *Publisher) PlaylistContext(ctx context.Context, name string, request PlaylistRequest) (PlaylistView, bool, error) {
	if request.Part != nil && request.MSN == nil {
		return PlaylistView{}, false, ErrPartWithoutMSN
	}
	for {
		p.mu.RLock()
		view, ok := p.playlistViewLocked(name, request.PlaylistOptions)
		if !ok {
			p.mu.RUnlock()
			return PlaylistView{}, false, nil
		}
		ready, err := p.playlistRequestReadyLocked(name, request, view.Revision)
		if ready && request.MSN != nil {
			if t := p.trackForPlaylistLocked(name); t != nil && *request.MSN < t.mediaSequence {
				view, _ = p.playlistViewLocked(name, PlaylistOptions{})
			}
		}
		if err != nil {
			p.mu.RUnlock()
			return PlaylistView{}, true, err
		}
		if ready {
			p.mu.RUnlock()
			return view, true, nil
		}
		changed := p.waitChan()
		p.mu.RUnlock()
		select {
		case <-ctx.Done():
			return PlaylistView{}, true, ctx.Err()
		case <-changed:
		}
	}
}

func (p *Publisher) playlistRequestReadyLocked(name string, request PlaylistRequest, revision uint64) (bool, error) {
	t := p.trackForPlaylistLocked(name)
	if request.MSN == nil {
		return revision > request.AfterRevision, nil
	}
	if t == nil {
		return false, fmt.Errorf("hls: blocking reload is only available for media playlists")
	}
	if t.complete || *request.MSN < t.mediaSequence {
		return true, nil
	}

	lastKnown := t.nextMSN()
	if len(t.parts) == 0 && lastKnown > 0 {
		lastKnown--
	}
	if *request.MSN > lastKnown+2 {
		return false, ErrPlaylistRequestAhead
	}
	if request.Part == nil {
		return *request.MSN < t.nextMSN(), nil
	}
	if *request.MSN < t.nextMSN() {
		return true, nil
	}
	if *request.MSN == t.nextMSN() && *request.Part < uint64(len(t.parts)) {
		return true, nil
	}

	partTarget := t.partTarget
	if partTarget <= 0 {
		partTarget = p.cfg.PartTarget.Seconds()
	}
	advanceLimit := uint64(3)
	if partTarget > 0 {
		advanceLimit = uint64(math.Ceil(3 / partTarget))
		if advanceLimit < 3 {
			advanceLimit = 3
		}
	}
	lastPart := uint64(0)
	if len(t.parts) > 0 {
		lastPart = t.parts[len(t.parts)-1].Index
	}
	if *request.MSN >= t.nextMSN() && *request.Part > lastPart+advanceLimit {
		return false, ErrPlaylistRequestAhead
	}
	return false, nil
}

func (p *Publisher) trackForPlaylistLocked(name string) *track {
	trackName, ok := strings.CutSuffix(name, ".m3u8")
	if !ok {
		return nil
	}
	return p.tracks[trackName]
}

func (p *Publisher) Asset(name string) (string, bool) {
	path, _, ok := p.AssetInfo(name)
	return path, ok
}

func (p *Publisher) AssetInfo(name string) (string, time.Time, bool) {
	p.mu.RLock()
	asset, ok := p.assets[name]
	p.mu.RUnlock()
	if !ok {
		return "", time.Time{}, false
	}
	return asset.path, asset.modTime, true
}

func (p *Publisher) AssetContext(ctx context.Context, name string) (string, bool, error) {
	path, _, ok, err := p.AssetInfoContext(ctx, name)
	return path, ok, err
}

func (p *Publisher) AssetInfoContext(ctx context.Context, name string) (string, time.Time, bool, error) {
	for {
		p.mu.RLock()
		if asset, ok := p.assets[name]; ok {
			p.mu.RUnlock()
			return asset.path, asset.modTime, true, nil
		}
		if !p.isActiveHintLocked(name) {
			p.mu.RUnlock()
			return "", time.Time{}, false, nil
		}
		changed := p.waitChan()
		p.mu.RUnlock()
		select {
		case <-ctx.Done():
			return "", time.Time{}, true, ctx.Err()
		case <-changed:
		}
	}
}

func (p *Publisher) isActiveHintLocked(name string) bool {
	for _, trackName := range p.order {
		t := p.tracks[trackName]
		if !t.complete && t.hasHint && t.hint.Name == name {
			return true
		}
	}
	return false
}

func (p *Publisher) Frontier() map[string]uint64 {
	p.mu.RLock()
	defer p.mu.RUnlock()
	out := make(map[string]uint64, len(p.tracks))
	for name, t := range p.tracks {
		out[name] = t.frontier
	}
	return out
}

func (p *Publisher) CacheUsage() (int64, int) {
	p.mu.RLock()
	bytes := p.cacheBytes
	items := len(p.assets)
	p.mu.RUnlock()
	return bytes, items
}
