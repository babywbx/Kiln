package epg

import (
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const DefaultTimezone = "UTC"

type Text struct {
	Lang  string `json:"lang,omitempty"`
	Value string `json:"value"`
}

type Icon struct {
	Src    string `json:"src"`
	Width  string `json:"width,omitempty"`
	Height string `json:"height,omitempty"`
}

type Timestamp struct {
	Time   time.Time `json:"time"`
	Offset string    `json:"offset"`
	Raw    string    `json:"-"`
}

func (t Timestamp) String() string {
	var buf [20]byte
	n := t.formatInto(&buf)
	return string(buf[:n])
}

func (t Timestamp) formatInto(buf *[20]byte) int {
	offset := t.Offset
	seconds, ok := parseOffset(offset)
	if !ok {
		_, seconds = t.Time.Zone()
		offset = formatOffset(seconds)
	}
	tm := t.Time.In(fixedZoneFor(seconds))
	year, month, day := tm.Date()
	hour, min, sec := tm.Clock()
	put4Digits(buf[0:4], year)
	put2Digits(buf[4:6], int(month))
	put2Digits(buf[6:8], day)
	put2Digits(buf[8:10], hour)
	put2Digits(buf[10:12], min)
	put2Digits(buf[12:14], sec)
	buf[14] = ' '
	copy(buf[15:20], offset)
	return 15 + len(offset)
}

type Channel struct {
	ID           string   `json:"id"`
	DisplayNames []Text   `json:"display_names,omitempty"`
	Icons        []Icon   `json:"icons,omitempty"`
	URLs         []string `json:"urls,omitempty"`
	InnerXML     string   `json:"-"`
}

type Programme struct {
	Start        Timestamp  `json:"start"`
	Stop         *Timestamp `json:"stop,omitempty"`
	PDCStart     *Timestamp `json:"pdc_start,omitempty"`
	VPSStart     *Timestamp `json:"vps_start,omitempty"`
	Channel      string     `json:"channel"`
	Titles       []Text     `json:"titles,omitempty"`
	SubTitles    []Text     `json:"sub_titles,omitempty"`
	Descriptions []Text     `json:"descriptions,omitempty"`
	Categories   []Text     `json:"categories,omitempty"`
	ShowView     string     `json:"showview,omitempty"`
	VideoPlus    string     `json:"videoplus,omitempty"`
	ClumpIndex   string     `json:"clump_index,omitempty"`
	InnerXML     string     `json:"-"`
}

type Document struct {
	Date              string      `json:"date,omitempty"`
	SourceInfoURL     string      `json:"source_info_url,omitempty"`
	SourceInfoName    string      `json:"source_info_name,omitempty"`
	SourceDataURL     string      `json:"source_data_url,omitempty"`
	GeneratorInfoName string      `json:"generator_info_name,omitempty"`
	GeneratorInfoURL  string      `json:"generator_info_url,omitempty"`
	Channels          []Channel   `json:"channels"`
	Programmes        []Programme `json:"programmes"`
}

type Handler struct {
	Header    func(Document) error
	Channel   func(Channel) error
	Programme func(Programme) error
}

const (
	minFixedOffsetSec  = -12 * 3600
	maxFixedOffsetSec  = 14 * 3600
	fixedOffsetStepSec = 15 * 60
	fixedOffsetSlots   = (maxFixedOffsetSec-minFixedOffsetSec)/fixedOffsetStepSec + 1
)

var (
	sourceLocationCache sync.Map
	otherFixedZoneCache sync.Map
	fixedOffsetZones    [fixedOffsetSlots]*time.Location
	fixedOffsetStrings  [fixedOffsetSlots]string

	emptyTexts = []Text{}
	emptyIcons = []Icon{}

	scannerBufPool = sync.Pool{
		New: func() any {
			b := make([]byte, 64*1024)
			return &b
		},
	}
)

func init() {
	for i := range fixedOffsetSlots {
		sec := minFixedOffsetSec + i*fixedOffsetStepSec
		str := buildOffsetString(sec)
		fixedOffsetStrings[i] = str
		fixedOffsetZones[i] = time.FixedZone("", sec)
	}
}

func buildOffsetString(seconds int) string {
	var buf [5]byte
	buf[0] = '+'
	if seconds < 0 {
		buf[0] = '-'
		seconds = -seconds
	}
	put2Digits(buf[1:3], seconds/3600)
	put2Digits(buf[3:5], (seconds%3600)/60)
	return string(buf[:])
}

func fixedZoneFor(seconds int) *time.Location {
	if seconds >= minFixedOffsetSec && seconds <= maxFixedOffsetSec && (seconds-minFixedOffsetSec)%fixedOffsetStepSec == 0 {
		return fixedOffsetZones[(seconds-minFixedOffsetSec)/fixedOffsetStepSec]
	}
	if cached, ok := otherFixedZoneCache.Load(seconds); ok {
		return cached.(*time.Location)
	}
	loc := time.FixedZone("", seconds)
	otherFixedZoneCache.Store(seconds, loc)
	return loc
}

func formatOffset(seconds int) string {
	if seconds >= minFixedOffsetSec && seconds <= maxFixedOffsetSec && (seconds-minFixedOffsetSec)%fixedOffsetStepSec == 0 {
		return fixedOffsetStrings[(seconds-minFixedOffsetSec)/fixedOffsetStepSec]
	}
	return buildOffsetString(seconds)
}

func internOffsetString(raw string, seconds int) string {
	if seconds >= minFixedOffsetSec && seconds <= maxFixedOffsetSec && (seconds-minFixedOffsetSec)%fixedOffsetStepSec == 0 {
		cached := fixedOffsetStrings[(seconds-minFixedOffsetSec)/fixedOffsetStepSec]
		if cached == raw {
			return cached
		}
	}
	return raw
}

func loadSourceLocation(sourceTimezone string) (*time.Location, error) {
	trimmed := strings.TrimSpace(sourceTimezone)
	if trimmed == "" || trimmed == DefaultTimezone {
		return time.UTC, nil
	}
	if cached, ok := sourceLocationCache.Load(trimmed); ok {
		return cached.(*time.Location), nil
	}
	location, err := time.LoadLocation(trimmed)
	if err != nil {
		return nil, fmt.Errorf("load XMLTV timezone %q: %w", trimmed, err)
	}
	sourceLocationCache.Store(trimmed, location)
	return location, nil
}

type docArena struct {
	tsChunk   []Timestamp
	textChunk []Text
	iconChunk []Icon
	urlChunk  []string
}

func (a *docArena) allocTimestamp(ts Timestamp) *Timestamp {
	if a == nil {
		out := ts
		return &out
	}
	if len(a.tsChunk) == 0 {
		a.tsChunk = make([]Timestamp, 256)
	}
	ptr := &a.tsChunk[0]
	*ptr = ts
	a.tsChunk = a.tsChunk[1:]
	return ptr
}

func (a *docArena) allocSingleText(t Text) []Text {
	if a == nil {
		return []Text{t}
	}
	if len(a.textChunk) == 0 {
		a.textChunk = make([]Text, 512)
	}
	a.textChunk[0] = t
	out := a.textChunk[0:1:1]
	a.textChunk = a.textChunk[1:]
	return out
}

func (a *docArena) allocSingleIcon(ic Icon) []Icon {
	if a == nil {
		return []Icon{ic}
	}
	if len(a.iconChunk) == 0 {
		a.iconChunk = make([]Icon, 64)
	}
	a.iconChunk[0] = ic
	out := a.iconChunk[0:1:1]
	a.iconChunk = a.iconChunk[1:]
	return out
}

func (a *docArena) allocSingleURL(u string) []string {
	if a == nil {
		return []string{u}
	}
	if len(a.urlChunk) == 0 {
		a.urlChunk = make([]string, 64)
	}
	a.urlChunk[0] = u
	out := a.urlChunk[0:1:1]
	a.urlChunk = a.urlChunk[1:]
	return out
}

func Scan(r io.Reader, sourceTimezone string, handler Handler) error {
	return scanStream(r, sourceTimezone, handler, false, nil)
}

func scanIngest(r io.Reader, sourceTimezone string, handler Handler) error {
	return scanStream(r, sourceTimezone, handler, true, nil)
}

func Parse(r io.Reader, sourceTimezone string) (*Document, error) {
	doc := &Document{Channels: make([]Channel, 0), Programmes: make([]Programme, 0)}
	var arena docArena
	err := scanStream(r, sourceTimezone, Handler{
		Header: func(header Document) error {
			header.Channels, header.Programmes = doc.Channels, doc.Programmes
			*doc = header
			return nil
		},
		Channel: func(channel Channel) error {
			doc.Channels = append(doc.Channels, channel)
			return nil
		},
		Programme: func(programme Programme) error {
			doc.Programmes = append(doc.Programmes, programme)
			return nil
		},
	}, false, &arena)
	if err != nil {
		return nil, err
	}
	return doc, nil
}

func ParseBytes(data []byte, sourceTimezone string) (*Document, error) {
	location, err := loadSourceLocation(sourceTimezone)
	if err != nil {
		return nil, err
	}
	estProg := len(data) / 320
	estChan := max(estProg/32, 0)
	doc := &Document{
		Channels:   make([]Channel, 0, estChan),
		Programmes: make([]Programme, 0, estProg),
	}
	var arena docArena
	scanner := xmlScanner{
		buf:        data,
		rawStr:     string(data),
		hasRawStr:  true,
		end:        len(data),
		eof:        true,
		location:   location,
		ingestOnly: false,
		arena:      &arena,
	}
	err = scanner.run(Handler{
		Header: func(header Document) error {
			header.Channels, header.Programmes = doc.Channels, doc.Programmes
			*doc = header
			return nil
		},
		Channel: func(channel Channel) error {
			doc.Channels = append(doc.Channels, channel)
			return nil
		},
		Programme: func(programme Programme) error {
			doc.Programmes = append(doc.Programmes, programme)
			return nil
		},
	})
	if err != nil {
		return nil, err
	}
	return doc, nil
}

func scanStream(r io.Reader, sourceTimezone string, handler Handler, ingestOnly bool, arena *docArena) error {
	location, err := loadSourceLocation(sourceTimezone)
	if err != nil {
		return err
	}
	bufPtr := scannerBufPool.Get().(*[]byte)
	buf := *bufPtr
	defer func() {
		if len(buf) <= 256*1024 {
			*bufPtr = buf
			scannerBufPool.Put(bufPtr)
		}
	}()
	scanner := xmlScanner{
		r:          r,
		buf:        buf,
		location:   location,
		ingestOnly: ingestOnly,
		arena:      arena,
	}
	err = scanner.run(handler)
	buf = scanner.buf
	return err
}

type xmlScanner struct {
	r          io.Reader
	buf        []byte
	rawStr     string
	hasRawStr  bool
	pos        int
	end        int
	eof        bool
	location   *time.Location
	ingestOnly bool
	arena      *docArena
	scratch    []byte
	textBuf    []byte
	stack      []string
}

func (s *xmlScanner) sliceString(start, end int) string {
	if start >= end {
		return ""
	}
	if s.hasRawStr {
		return s.rawStr[start:end]
	}
	return string(s.buf[start:end])
}

func (s *xmlScanner) compact() {
	if s.r == nil || s.pos < len(s.buf)/2 {
		return
	}
	rem := s.end - s.pos
	if rem > 0 {
		copy(s.buf, s.buf[s.pos:s.end])
	}
	s.pos = 0
	s.end = rem
}

func (s *xmlScanner) fill() error {
	if s.r == nil || s.eof {
		s.eof = true
		return nil
	}
	if s.end == len(s.buf) {
		newCap := max(len(s.buf)*2, 64*1024)
		newBuf := make([]byte, newCap)
		copy(newBuf, s.buf[:s.end])
		s.buf = newBuf
	}
	for range 100 {
		n, err := s.r.Read(s.buf[s.end:])
		s.end += n
		if n > 0 {
			if err == io.EOF {
				s.eof = true
			} else if err != nil {
				return err
			}
			return nil
		}
		if err == io.EOF {
			s.eof = true
			return nil
		}
		if err != nil {
			return err
		}
	}
	return io.ErrNoProgress
}

func (s *xmlScanner) ensure(n int) error {
	for s.end-s.pos < n && !s.eof {
		if err := s.fill(); err != nil {
			return err
		}
	}
	return nil
}

func (s *xmlScanner) skipXMLSpace() error {
	for {
		for s.pos < s.end {
			c := s.buf[s.pos]
			if c == ' ' || c == '\t' || c == '\n' || c == '\r' {
				s.pos++
				continue
			}
			return nil
		}
		if s.eof {
			return nil
		}
		if err := s.fill(); err != nil {
			return err
		}
	}
}

func (s *xmlScanner) findByte(target byte) (int, error) {
	searchFrom := s.pos
	for {
		if idx := bytes.IndexByte(s.buf[searchFrom:s.end], target); idx >= 0 {
			return searchFrom + idx, nil
		}
		if s.eof {
			return -1, io.ErrUnexpectedEOF
		}
		searchFrom = s.end
		if err := s.fill(); err != nil {
			return -1, err
		}
	}
}

func isXMLNameStart(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_' || c >= 0x80
}

func isXMLNameChar(c byte) bool {
	return isXMLNameStart(c) || (c >= '0' && c <= '9') || c == '-' || c == '.' || c == ':'
}

func (s *xmlScanner) readXMLName() (int, int, error) {
	if err := s.ensure(1); err != nil {
		return 0, 0, err
	}
	if s.pos >= s.end || !isXMLNameStart(s.buf[s.pos]) {
		return 0, 0, errors.New("invalid XML name")
	}
	start := s.pos
	s.pos++
	colonSeen := false
	for {
		for s.pos < s.end {
			c := s.buf[s.pos]
			if !isXMLNameChar(c) {
				if s.buf[s.pos-1] == ':' {
					return 0, 0, errors.New("invalid XML name trailing colon")
				}
				return start, s.pos, nil
			}
			if c == ':' {
				if colonSeen {
					return 0, 0, errors.New("invalid XML name multiple colons")
				}
				colonSeen = true
			}
			s.pos++
		}
		if s.eof {
			if s.buf[s.pos-1] == ':' {
				return 0, 0, errors.New("invalid XML name trailing colon")
			}
			return start, s.pos, nil
		}
		if err := s.fill(); err != nil {
			return 0, 0, err
		}
	}
}

func xmlLocalBytes(b []byte) []byte {
	if idx := bytes.IndexByte(b, ':'); idx >= 0 {
		return b[idx+1:]
	}
	return b
}

func (s *xmlScanner) skipComment() error {
	searchFrom := s.pos
	for {
		if idx := bytes.Index(s.buf[searchFrom:s.end], []byte("--")); idx >= 0 {
			at := searchFrom + idx
			for s.end-at < 3 && !s.eof {
				if err := s.fill(); err != nil {
					return err
				}
			}
			if s.end-at < 3 || s.buf[at+2] != '>' {
				return errors.New("invalid XML comment")
			}
			s.pos = at + 3
			return nil
		}
		if s.eof {
			return io.ErrUnexpectedEOF
		}
		searchFrom = max(s.pos, s.end-1)
		if err := s.fill(); err != nil {
			return err
		}
	}
}

func (s *xmlScanner) skipPI() error {
	searchFrom := s.pos
	for {
		if idx := bytes.Index(s.buf[searchFrom:s.end], []byte("?>")); idx >= 0 {
			s.pos = searchFrom + idx + 2
			return nil
		}
		if s.eof {
			return io.ErrUnexpectedEOF
		}
		searchFrom = max(s.pos, s.end-1)
		if err := s.fill(); err != nil {
			return err
		}
	}
}

func (s *xmlScanner) readCDATA() (int, int, error) {
	start := s.pos
	searchFrom := s.pos
	for {
		if idx := bytes.Index(s.buf[searchFrom:s.end], []byte("]]>")); idx >= 0 {
			end := searchFrom + idx
			s.pos = end + 3
			return start, end, nil
		}
		if s.eof {
			return 0, 0, io.ErrUnexpectedEOF
		}
		searchFrom = max(start, s.end-2)
		if err := s.fill(); err != nil {
			return 0, 0, err
		}
	}
}

func (s *xmlScanner) skipDoctype() error {
	bracketDepth := 0
	var quote byte
	for {
		if err := s.ensure(4); err != nil {
			return err
		}
		if s.pos >= s.end {
			return io.ErrUnexpectedEOF
		}
		c := s.buf[s.pos]
		if quote != 0 {
			s.pos++
			if c == quote {
				quote = 0
			}
			continue
		}
		if c == '"' || c == '\'' {
			quote = c
			s.pos++
			continue
		}
		if c == '<' && s.end-s.pos >= 4 && string(s.buf[s.pos:s.pos+4]) == "<!--" {
			s.pos += 4
			if err := s.skipComment(); err != nil {
				return err
			}
			continue
		}
		s.pos++
		switch c {
		case '[':
			bracketDepth++
		case ']':
			if bracketDepth == 0 {
				return errors.New("unexpected ] in XML declaration")
			}
			bracketDepth--
		case '>':
			if bracketDepth == 0 {
				return nil
			}
		}
	}
}

func (s *xmlScanner) validateEntities(b []byte) error {
	if bytes.IndexByte(b, '&') < 0 {
		return nil
	}
	for len(b) > 0 {
		amp := bytes.IndexByte(b, '&')
		if amp < 0 {
			return nil
		}
		b = b[amp+1:]
		semi := bytes.IndexByte(b, ';')
		if semi <= 0 {
			return errors.New("malformed XML entity")
		}
		if _, ok := decodeEntity(b[:semi]); !ok {
			return errors.New("unknown XML entity")
		}
		b = b[semi+1:]
	}
	return nil
}

func decodeEntity(ent []byte) (rune, bool) {
	switch string(ent) {
	case "amp":
		return '&', true
	case "lt":
		return '<', true
	case "gt":
		return '>', true
	case "quot":
		return '"', true
	case "apos":
		return '\'', true
	}
	if len(ent) < 2 || ent[0] != '#' {
		return 0, false
	}
	var val uint32
	if ent[1] == 'x' || ent[1] == 'X' {
		digits := ent[2:]
		if len(digits) == 0 || len(digits) > 6 {
			return 0, false
		}
		for _, d := range digits {
			val <<= 4
			switch {
			case d >= '0' && d <= '9':
				val |= uint32(d - '0')
			case d >= 'a' && d <= 'f':
				val |= uint32(d - 'a' + 10)
			case d >= 'A' && d <= 'F':
				val |= uint32(d - 'A' + 10)
			default:
				return 0, false
			}
		}
	} else {
		digits := ent[1:]
		if len(digits) == 0 || len(digits) > 7 {
			return 0, false
		}
		for _, d := range digits {
			if d < '0' || d > '9' {
				return 0, false
			}
			val = val*10 + uint32(d-'0')
		}
	}
	if val == 0 || val > utf8.MaxRune || (val >= 0xD800 && val <= 0xDFFF) {
		return 0, false
	}
	return rune(val), true
}

func (s *xmlScanner) unescapeRange(start, end int, isAttr bool) (string, error) {
	b := s.buf[start:end]
	if isAttr {
		if bytes.IndexByte(b, '&') < 0 && bytes.IndexByte(b, '\r') < 0 &&
			bytes.IndexByte(b, '\n') < 0 && bytes.IndexByte(b, '\t') < 0 {
			return s.sliceString(start, end), nil
		}
	} else {
		if bytes.IndexByte(b, '&') < 0 && bytes.IndexByte(b, '\r') < 0 {
			return s.sliceString(start, end), nil
		}
	}
	s.scratch = s.scratch[:0]
	var err error
	s.scratch, err = appendUnescapedXML(s.scratch, b, isAttr)
	if err != nil {
		return "", err
	}
	return string(s.scratch), nil
}

func appendUnescapedXML(dst, b []byte, isAttr bool) ([]byte, error) {
	for i := 0; i < len(b); i++ {
		c := b[i]
		if c == '\r' {
			if i+1 < len(b) && b[i+1] == '\n' {
				i++
			}
			if isAttr {
				dst = append(dst, ' ')
			} else {
				dst = append(dst, '\n')
			}
			continue
		}
		if isAttr && (c == '\n' || c == '\t') {
			dst = append(dst, ' ')
			continue
		}
		if c == '&' {
			semi := bytes.IndexByte(b[i+1:], ';')
			if semi <= 0 {
				return dst, errors.New("malformed XML entity")
			}
			r, ok := decodeEntity(b[i+1 : i+1+semi])
			if !ok {
				return dst, errors.New("unknown XML entity")
			}
			dst = utf8.AppendRune(dst, r)
			i += semi + 1
			continue
		}
		dst = append(dst, c)
	}
	return dst, nil
}

func (s *xmlScanner) scanAttributes(onAttr func(localName []byte, valStart, valEnd int) error) (bool, error) {
	for {
		hadSpace := false
		for {
			for s.pos < s.end {
				c := s.buf[s.pos]
				if c == ' ' || c == '\t' || c == '\n' || c == '\r' {
					hadSpace = true
					s.pos++
					continue
				}
				break
			}
			if s.pos < s.end || s.eof {
				break
			}
			if err := s.fill(); err != nil {
				return false, err
			}
		}
		if err := s.ensure(2); err != nil {
			return false, err
		}
		if s.pos >= s.end {
			return false, io.ErrUnexpectedEOF
		}
		c := s.buf[s.pos]
		if c == '>' {
			s.pos++
			return false, nil
		}
		if c == '/' {
			if s.pos+1 >= s.end || s.buf[s.pos+1] != '>' {
				return false, errors.New("expected />")
			}
			s.pos += 2
			return true, nil
		}
		if !hadSpace {
			return false, errors.New("missing space before XML attribute")
		}
		nameStart, nameEnd, err := s.readXMLName()
		if err != nil {
			return false, err
		}
		if err := s.skipXMLSpace(); err != nil {
			return false, err
		}
		if err := s.ensure(1); err != nil {
			return false, err
		}
		if s.pos >= s.end || s.buf[s.pos] != '=' {
			return false, errors.New("expected = after XML attribute name")
		}
		s.pos++
		if err := s.skipXMLSpace(); err != nil {
			return false, err
		}
		if err := s.ensure(1); err != nil {
			return false, err
		}
		if s.pos >= s.end || (s.buf[s.pos] != '"' && s.buf[s.pos] != '\'') {
			return false, errors.New("expected quoted XML attribute value")
		}
		quote := s.buf[s.pos]
		s.pos++
		valStart := s.pos
		valEnd, err := s.findByte(quote)
		if err != nil {
			return false, err
		}
		if bytes.IndexByte(s.buf[valStart:valEnd], '<') >= 0 {
			return false, errors.New("unescaped < in XML attribute")
		}
		s.pos = valEnd + 1
		if onAttr != nil {
			if err := onAttr(xmlLocalBytes(s.buf[nameStart:nameEnd]), valStart, valEnd); err != nil {
				return false, err
			}
		} else {
			if err := s.validateEntities(s.buf[valStart:valEnd]); err != nil {
				return false, err
			}
		}
	}
}

func (s *xmlScanner) expectEndTagBytes(want []byte) error {
	nameStart, nameEnd, err := s.readXMLName()
	if err != nil {
		return err
	}
	if !bytes.Equal(s.buf[nameStart:nameEnd], want) {
		return fmt.Errorf("XML end tag </%s> does not match <%s>", s.buf[nameStart:nameEnd], want)
	}
	if err := s.skipXMLSpace(); err != nil {
		return err
	}
	if err := s.ensure(1); err != nil {
		return err
	}
	if s.pos >= s.end || s.buf[s.pos] != '>' {
		return errors.New("expected > closing end tag")
	}
	s.pos++
	return nil
}

func (s *xmlScanner) skipElementPinned(openStart, openEnd int) error {
	var ranges [8][2]int
	depth := 1
	ranges[0] = [2]int{openStart, openEnd}
	var overflow [][2]int

	for depth > 0 {
		lt, err := s.findByte('<')
		if err != nil {
			return err
		}
		if err := s.validateEntities(s.buf[s.pos:lt]); err != nil {
			return err
		}
		s.pos = lt
		if err := s.ensure(9); err != nil {
			return err
		}
		if s.pos+1 >= s.end {
			return io.ErrUnexpectedEOF
		}
		switch s.buf[s.pos+1] {
		case '/':
			s.pos += 2
			var top [2]int
			if depth <= len(ranges) {
				top = ranges[depth-1]
			} else {
				top = overflow[len(overflow)-1]
				overflow = overflow[:len(overflow)-1]
			}
			depth--
			if err := s.expectEndTagBytes(s.buf[top[0]:top[1]]); err != nil {
				return err
			}
		case '!':
			if s.end-s.pos >= 4 && s.buf[s.pos+2] == '-' && s.buf[s.pos+3] == '-' {
				s.pos += 4
				if err := s.skipComment(); err != nil {
					return err
				}
			} else if s.end-s.pos >= 9 && string(s.buf[s.pos:s.pos+9]) == "<![CDATA[" {
				s.pos += 9
				if _, _, err := s.readCDATA(); err != nil {
					return err
				}
			} else {
				return errors.New("unexpected declaration inside XML element")
			}
		case '?':
			s.pos += 2
			if err := s.skipPI(); err != nil {
				return err
			}
		default:
			s.pos++
			nStart, nEnd, err := s.readXMLName()
			if err != nil {
				return err
			}
			selfClosing, err := s.scanAttributes(nil)
			if err != nil {
				return err
			}
			if !selfClosing {
				if depth < len(ranges) {
					ranges[depth] = [2]int{nStart, nEnd}
				} else {
					overflow = append(overflow, [2]int{nStart, nEnd})
				}
				depth++
			}
		}
	}
	return nil
}

func (s *xmlScanner) expectEndTag(want string) error {
	nameStart, nameEnd, err := s.readXMLName()
	if err != nil {
		return err
	}
	if string(s.buf[nameStart:nameEnd]) != want {
		return fmt.Errorf("XML end tag </%s> does not match <%s>", s.buf[nameStart:nameEnd], want)
	}
	if err := s.skipXMLSpace(); err != nil {
		return err
	}
	if err := s.ensure(1); err != nil {
		return err
	}
	if s.pos >= s.end || s.buf[s.pos] != '>' {
		return errors.New("expected > closing end tag")
	}
	s.pos++
	return nil
}

func (s *xmlScanner) skipElement(openTagName string, allowCompact bool) error {
	s.stack = append(s.stack[:0], openTagName)
	for len(s.stack) > 0 {
		if allowCompact {
			s.compact()
		}
		lt, err := s.findByte('<')
		if err != nil {
			return err
		}
		if err := s.validateEntities(s.buf[s.pos:lt]); err != nil {
			return err
		}
		s.pos = lt
		if err := s.ensure(9); err != nil {
			return err
		}
		if s.pos+1 >= s.end {
			return io.ErrUnexpectedEOF
		}
		switch s.buf[s.pos+1] {
		case '/':
			s.pos += 2
			top := s.stack[len(s.stack)-1]
			if err := s.expectEndTag(top); err != nil {
				return err
			}
			s.stack = s.stack[:len(s.stack)-1]
		case '!':
			if s.end-s.pos >= 4 && string(s.buf[s.pos:s.pos+4]) == "<!--" {
				s.pos += 4
				if err := s.skipComment(); err != nil {
					return err
				}
			} else if s.end-s.pos >= 9 && string(s.buf[s.pos:s.pos+9]) == "<![CDATA[" {
				s.pos += 9
				if _, _, err := s.readCDATA(); err != nil {
					return err
				}
			} else {
				return errors.New("unexpected declaration inside XML element")
			}
		case '?':
			s.pos += 2
			if err := s.skipPI(); err != nil {
				return err
			}
		default:
			s.pos++
			nStart, nEnd, err := s.readXMLName()
			if err != nil {
				return err
			}
			childName := string(s.buf[nStart:nEnd])
			selfClosing, err := s.scanAttributes(nil)
			if err != nil {
				return err
			}
			if !selfClosing {
				s.stack = append(s.stack, childName)
			}
		}
	}
	return nil
}

func (s *xmlScanner) readElementText(openNameStart, openNameEnd int) (string, error) {
	textStart := s.pos
	lt, err := s.findByte('<')
	if err != nil {
		return "", err
	}
	openLen := openNameEnd - openNameStart
	if err := s.ensure(lt - s.pos + 3 + openLen); err != nil {
		return "", err
	}
	if lt+2+openLen < s.end && s.buf[lt+1] == '/' &&
		bytes.Equal(s.buf[lt+2:lt+2+openLen], s.buf[openNameStart:openNameEnd]) {
		afterName := lt + 2 + openLen
		if s.buf[afterName] == '>' {
			s.pos = afterName + 1
			return s.unescapeRange(textStart, lt, false)
		}
	}

	openName := string(s.buf[openNameStart:openNameEnd])
	s.textBuf = s.textBuf[:0]
	if lt > textStart {
		s.textBuf, err = appendUnescapedXML(s.textBuf, s.buf[textStart:lt], false)
		if err != nil {
			return "", err
		}
	}
	s.pos = lt
	for {
		if err := s.ensure(9); err != nil {
			return "", err
		}
		if s.pos+1 >= s.end {
			return "", io.ErrUnexpectedEOF
		}
		switch s.buf[s.pos+1] {
		case '/':
			s.pos += 2
			if err := s.expectEndTag(openName); err != nil {
				return "", err
			}
			return string(s.textBuf), nil
		case '!':
			if s.end-s.pos >= 9 && string(s.buf[s.pos:s.pos+9]) == "<![CDATA[" {
				s.pos += 9
				cStart, cEnd, err := s.readCDATA()
				if err != nil {
					return "", err
				}
				s.textBuf = append(s.textBuf, s.buf[cStart:cEnd]...)
			} else if s.end-s.pos >= 4 && string(s.buf[s.pos:s.pos+4]) == "<!--" {
				s.pos += 4
				if err := s.skipComment(); err != nil {
					return "", err
				}
			} else {
				return "", errors.New("unexpected declaration inside XML element")
			}
		case '?':
			s.pos += 2
			if err := s.skipPI(); err != nil {
				return "", err
			}
		default:
			s.pos++
			nStart, nEnd, err := s.readXMLName()
			if err != nil {
				return "", err
			}
			selfClosing, err := s.scanAttributes(nil)
			if err != nil {
				return "", err
			}
			if !selfClosing {
				if err := s.skipElementPinned(nStart, nEnd); err != nil {
					return "", err
				}
			}
		}
		segStart := s.pos
		nextLT, err := s.findByte('<')
		if err != nil {
			return "", err
		}
		if nextLT > segStart {
			s.textBuf, err = appendUnescapedXML(s.textBuf, s.buf[segStart:nextLT], false)
			if err != nil {
				return "", err
			}
		}
		s.pos = nextLT
	}
}

func (s *xmlScanner) run(handler Handler) error {
	rootName, rootSelfClosing, header, err := s.scanRootElement()
	if err != nil {
		return err
	}
	if handler.Header != nil {
		if err := handler.Header(header); err != nil {
			return err
		}
	}
	if rootSelfClosing {
		return nil
	}
	for {
		s.compact()
		lt, err := s.findByte('<')
		if err != nil {
			return fmt.Errorf("decode XMLTV: %w", err)
		}
		if err := s.validateEntities(s.buf[s.pos:lt]); err != nil {
			return fmt.Errorf("decode XMLTV: %w", err)
		}
		s.pos = lt
		if err := s.ensure(9); err != nil {
			return fmt.Errorf("decode XMLTV: %w", err)
		}
		if s.pos+1 >= s.end {
			return fmt.Errorf("decode XMLTV: %w", io.ErrUnexpectedEOF)
		}
		switch s.buf[s.pos+1] {
		case '/':
			s.pos += 2
			if err := s.expectEndTag(rootName); err != nil {
				return fmt.Errorf("decode XMLTV: %w", err)
			}
			return nil
		case '!':
			if s.end-s.pos >= 4 && string(s.buf[s.pos:s.pos+4]) == "<!--" {
				s.pos += 4
				if err := s.skipComment(); err != nil {
					return fmt.Errorf("decode XMLTV: %w", err)
				}
			} else if s.end-s.pos >= 9 && string(s.buf[s.pos:s.pos+9]) == "<![CDATA[" {
				s.pos += 9
				if _, _, err := s.readCDATA(); err != nil {
					return fmt.Errorf("decode XMLTV: %w", err)
				}
			} else {
				return fmt.Errorf("decode XMLTV: unexpected declaration")
			}
		case '?':
			s.pos += 2
			if err := s.skipPI(); err != nil {
				return fmt.Errorf("decode XMLTV: %w", err)
			}
		default:
			s.pos++
			nStart, nEnd, err := s.readXMLName()
			if err != nil {
				return fmt.Errorf("decode XMLTV: %w", err)
			}
			local := xmlLocalBytes(s.buf[nStart:nEnd])
			switch string(local) {
			case "channel":
				ch, err := s.scanChannel(nStart, nEnd)
				if err != nil {
					return err
				}
				if handler.Channel != nil {
					if err := handler.Channel(ch); err != nil {
						return err
					}
				}
			case "programme":
				prog, err := s.scanProgramme(nStart, nEnd)
				if err != nil {
					return err
				}
				if handler.Programme != nil {
					if err := handler.Programme(prog); err != nil {
						return err
					}
				}
			default:
				tagName := string(s.buf[nStart:nEnd])
				selfClosing, err := s.scanAttributes(nil)
				if err != nil {
					return fmt.Errorf("decode XMLTV: %w", err)
				}
				if !selfClosing {
					if err := s.skipElement(tagName, true); err != nil {
						return fmt.Errorf("decode XMLTV: %w", err)
					}
				}
			}
		}
	}
}

func (s *xmlScanner) scanRootElement() (string, bool, Document, error) {
	var header Document
	for {
		if err := s.skipXMLSpace(); err != nil {
			return "", false, header, fmt.Errorf("decode XMLTV: %w", err)
		}
		if err := s.ensure(9); err != nil {
			return "", false, header, fmt.Errorf("decode XMLTV: %w", err)
		}
		if s.pos == 0 && s.end >= 3 && s.buf[0] == 0xEF && s.buf[1] == 0xBB && s.buf[2] == 0xBF {
			s.pos = 3
			continue
		}
		if s.pos >= s.end {
			return "", false, header, fmt.Errorf("decode XMLTV: %w", io.EOF)
		}
		if s.buf[s.pos] != '<' || s.pos+1 >= s.end {
			return "", false, header, fmt.Errorf("decode XMLTV: expected <")
		}
		switch s.buf[s.pos+1] {
		case '?':
			s.pos += 2
			if err := s.skipPI(); err != nil {
				return "", false, header, fmt.Errorf("decode XMLTV: %w", err)
			}
		case '!':
			if s.end-s.pos >= 4 && string(s.buf[s.pos:s.pos+4]) == "<!--" {
				s.pos += 4
				if err := s.skipComment(); err != nil {
					return "", false, header, fmt.Errorf("decode XMLTV: %w", err)
				}
			} else if s.end-s.pos >= 9 && strings.EqualFold(string(s.buf[s.pos:s.pos+9]), "<!DOCTYPE") {
				s.pos += 9
				if err := s.skipDoctype(); err != nil {
					return "", false, header, fmt.Errorf("decode XMLTV: %w", err)
				}
			} else {
				return "", false, header, fmt.Errorf("decode XMLTV: unexpected declaration")
			}
		case '/':
			return "", false, header, fmt.Errorf("decode XMLTV: unexpected end tag")
		default:
			s.pos++
			nStart, nEnd, err := s.readXMLName()
			if err != nil {
				return "", false, header, fmt.Errorf("decode XMLTV: %w", err)
			}
			fullName := string(s.buf[nStart:nEnd])
			local := string(xmlLocalBytes(s.buf[nStart:nEnd]))
			if local != "tv" {
				return "", false, header, fmt.Errorf("decode XMLTV: root is %q, want tv", local)
			}
			selfClosing, err := s.scanAttributes(func(attrLocal []byte, vStart, vEnd int) error {
				switch string(attrLocal) {
				case "date":
					val, err := s.unescapeRange(vStart, vEnd, true)
					header.Date = val
					return err
				case "source-info-url":
					val, err := s.unescapeRange(vStart, vEnd, true)
					header.SourceInfoURL = val
					return err
				case "source-info-name":
					val, err := s.unescapeRange(vStart, vEnd, true)
					header.SourceInfoName = val
					return err
				case "source-data-url":
					val, err := s.unescapeRange(vStart, vEnd, true)
					header.SourceDataURL = val
					return err
				case "generator-info-name":
					val, err := s.unescapeRange(vStart, vEnd, true)
					header.GeneratorInfoName = val
					return err
				case "generator-info-url":
					val, err := s.unescapeRange(vStart, vEnd, true)
					header.GeneratorInfoURL = val
					return err
				default:
					return s.validateEntities(s.buf[vStart:vEnd])
				}
			})
			if err != nil {
				return "", false, header, fmt.Errorf("decode XMLTV: %w", err)
			}
			return fullName, selfClosing, header, nil
		}
	}
}

func (s *xmlScanner) scanChannel(openStart, openEnd int) (Channel, error) {
	var ch Channel
	selfClosing, err := s.scanAttributes(func(attrLocal []byte, vStart, vEnd int) error {
		if string(attrLocal) == "id" {
			val, err := s.unescapeRange(vStart, vEnd, true)
			ch.ID = val
			return err
		}
		return s.validateEntities(s.buf[vStart:vEnd])
	})
	if err != nil {
		return Channel{}, fmt.Errorf("decode XMLTV channel %q: %w", ch.ID, err)
	}
	if selfClosing {
		ch.DisplayNames = emptyTexts
		ch.Icons = emptyIcons
		return ch, nil
	}

	innerStart := s.pos
	var name0 Text
	var nameCount int
	var extraNames []Text

	var icon0 Icon
	var iconCount int
	var extraIcons []Icon

	var url0 string
	var urlCount int
	var extraURLs []string

	for {
		lt, err := s.findByte('<')
		if err != nil {
			return Channel{}, fmt.Errorf("decode XMLTV channel %q: %w", ch.ID, err)
		}
		if err := s.validateEntities(s.buf[s.pos:lt]); err != nil {
			return Channel{}, fmt.Errorf("decode XMLTV channel %q: %w", ch.ID, err)
		}
		s.pos = lt
		if err := s.ensure(9); err != nil {
			return Channel{}, fmt.Errorf("decode XMLTV channel %q: %w", ch.ID, err)
		}
		if s.pos+1 >= s.end {
			return Channel{}, fmt.Errorf("decode XMLTV channel %q: %w", ch.ID, io.ErrUnexpectedEOF)
		}
		switch s.buf[s.pos+1] {
		case '/':
			innerEnd := s.pos
			s.pos += 2
			if err := s.expectEndTagBytes(s.buf[openStart:openEnd]); err != nil {
				return Channel{}, fmt.Errorf("decode XMLTV channel %q: %w", ch.ID, err)
			}
			ch.InnerXML = s.sliceString(innerStart, innerEnd)
			ch.DisplayNames = finalizeTexts(s.arena, name0, nameCount, extraNames)
			ch.Icons = finalizeIcons(s.arena, icon0, iconCount, extraIcons)
			ch.URLs = finalizeURLs(s.arena, url0, urlCount, extraURLs)
			return ch, nil
		case '!':
			if s.end-s.pos >= 4 && s.buf[s.pos+2] == '-' && s.buf[s.pos+3] == '-' {
				s.pos += 4
				if err := s.skipComment(); err != nil {
					return Channel{}, fmt.Errorf("decode XMLTV channel %q: %w", ch.ID, err)
				}
			} else if s.end-s.pos >= 9 && string(s.buf[s.pos:s.pos+9]) == "<![CDATA[" {
				s.pos += 9
				if _, _, err := s.readCDATA(); err != nil {
					return Channel{}, fmt.Errorf("decode XMLTV channel %q: %w", ch.ID, err)
				}
			} else {
				return Channel{}, fmt.Errorf("decode XMLTV channel %q: unexpected declaration", ch.ID)
			}
		case '?':
			s.pos += 2
			if err := s.skipPI(); err != nil {
				return Channel{}, fmt.Errorf("decode XMLTV channel %q: %w", ch.ID, err)
			}
		default:
			s.pos++
			cStart, cEnd, err := s.readXMLName()
			if err != nil {
				return Channel{}, fmt.Errorf("decode XMLTV channel %q: %w", ch.ID, err)
			}
			switch string(xmlLocalBytes(s.buf[cStart:cEnd])) {
			case "display-name":
				var lang string
				sc, err := s.scanAttributes(func(attrLocal []byte, vStart, vEnd int) error {
					if string(attrLocal) == "lang" {
						v, err := s.unescapeRange(vStart, vEnd, true)
						lang = v
						return err
					}
					return s.validateEntities(s.buf[vStart:vEnd])
				})
				if err != nil {
					return Channel{}, fmt.Errorf("decode XMLTV channel %q: %w", ch.ID, err)
				}
				var val string
				if !sc {
					val, err = s.readElementText(cStart, cEnd)
					if err != nil {
						return Channel{}, fmt.Errorf("decode XMLTV channel %q: %w", ch.ID, err)
					}
				}
				t := Text{Lang: lang, Value: val}
				if nameCount == 0 {
					name0 = t
				} else {
					extraNames = append(extraNames, t)
				}
				nameCount++
			case "icon":
				var ic Icon
				sc, err := s.scanAttributes(func(attrLocal []byte, vStart, vEnd int) error {
					switch string(attrLocal) {
					case "src":
						v, err := s.unescapeRange(vStart, vEnd, true)
						ic.Src = v
						return err
					case "width":
						v, err := s.unescapeRange(vStart, vEnd, true)
						ic.Width = v
						return err
					case "height":
						v, err := s.unescapeRange(vStart, vEnd, true)
						ic.Height = v
						return err
					default:
						return s.validateEntities(s.buf[vStart:vEnd])
					}
				})
				if err != nil {
					return Channel{}, fmt.Errorf("decode XMLTV channel %q: %w", ch.ID, err)
				}
				if !sc {
					if err := s.skipElementPinned(cStart, cEnd); err != nil {
						return Channel{}, fmt.Errorf("decode XMLTV channel %q: %w", ch.ID, err)
					}
				}
				if iconCount == 0 {
					icon0 = ic
				} else {
					extraIcons = append(extraIcons, ic)
				}
				iconCount++
			case "url":
				sc, err := s.scanAttributes(nil)
				if err != nil {
					return Channel{}, fmt.Errorf("decode XMLTV channel %q: %w", ch.ID, err)
				}
				var val string
				if !sc {
					val, err = s.readElementText(cStart, cEnd)
					if err != nil {
						return Channel{}, fmt.Errorf("decode XMLTV channel %q: %w", ch.ID, err)
					}
				}
				if urlCount == 0 {
					url0 = val
				} else {
					extraURLs = append(extraURLs, val)
				}
				urlCount++
			default:
				sc, err := s.scanAttributes(nil)
				if err != nil {
					return Channel{}, fmt.Errorf("decode XMLTV channel %q: %w", ch.ID, err)
				}
				if !sc {
					if err := s.skipElementPinned(cStart, cEnd); err != nil {
						return Channel{}, fmt.Errorf("decode XMLTV channel %q: %w", ch.ID, err)
					}
				}
			}
		}
	}
}

func (s *xmlScanner) scanProgramme(openStart, openEnd int) (Programme, error) {
	var startRaw, stopRaw, pdcRaw, vpsRaw string
	var prog Programme
	selfClosing, err := s.scanAttributes(func(attrLocal []byte, vStart, vEnd int) error {
		switch string(attrLocal) {
		case "start":
			v, err := s.unescapeRange(vStart, vEnd, true)
			startRaw = v
			return err
		case "stop":
			v, err := s.unescapeRange(vStart, vEnd, true)
			stopRaw = v
			return err
		case "pdc-start":
			v, err := s.unescapeRange(vStart, vEnd, true)
			pdcRaw = v
			return err
		case "vps-start":
			v, err := s.unescapeRange(vStart, vEnd, true)
			vpsRaw = v
			return err
		case "channel":
			v, err := s.unescapeRange(vStart, vEnd, true)
			prog.Channel = v
			return err
		case "showview":
			v, err := s.unescapeRange(vStart, vEnd, true)
			prog.ShowView = v
			return err
		case "videoplus":
			v, err := s.unescapeRange(vStart, vEnd, true)
			prog.VideoPlus = v
			return err
		case "clumpidx":
			v, err := s.unescapeRange(vStart, vEnd, true)
			prog.ClumpIndex = v
			return err
		default:
			return s.validateEntities(s.buf[vStart:vEnd])
		}
	})
	if err != nil {
		return Programme{}, fmt.Errorf("decode XMLTV programme %q body: %w", prog.Channel, err)
	}

	if !selfClosing {
		innerStart := s.pos
		if s.ingestOnly {
			innerEnd, err := s.skipProgrammeBody(openStart, openEnd)
			if err != nil {
				return Programme{}, fmt.Errorf("decode XMLTV programme %q body: %w", prog.Channel, err)
			}
			prog.InnerXML = s.sliceString(innerStart, innerEnd)
		} else {
			if err := s.scanProgrammeChildren(openStart, openEnd, innerStart, &prog); err != nil {
				return Programme{}, fmt.Errorf("decode XMLTV programme %q body: %w", prog.Channel, err)
			}
		}
	} else if !s.ingestOnly {
		prog.Titles = emptyTexts
		prog.SubTitles = emptyTexts
		prog.Descriptions = emptyTexts
		prog.Categories = emptyTexts
	}

	prog.Start, err = parseTimestamp(startRaw, s.location)
	if err != nil {
		return Programme{}, fmt.Errorf("decode XMLTV programme %q start: %w", prog.Channel, err)
	}
	if stopRaw != "" {
		ts, err := parseTimestamp(stopRaw, s.location)
		if err != nil {
			return Programme{}, fmt.Errorf("decode XMLTV programme %q stop: %w", prog.Channel, err)
		}
		prog.Stop = s.arena.allocTimestamp(ts)
	}
	if pdcRaw != "" {
		ts, err := parseTimestamp(pdcRaw, s.location)
		if err != nil {
			return Programme{}, fmt.Errorf("decode XMLTV programme %q pdc-start: %w", prog.Channel, err)
		}
		prog.PDCStart = s.arena.allocTimestamp(ts)
	}
	if vpsRaw != "" {
		ts, err := parseTimestamp(vpsRaw, s.location)
		if err != nil {
			return Programme{}, fmt.Errorf("decode XMLTV programme %q vps-start: %w", prog.Channel, err)
		}
		prog.VPSStart = s.arena.allocTimestamp(ts)
	}
	return prog, nil
}

func (s *xmlScanner) skipProgrammeBody(openStart, openEnd int) (int, error) {
	var ranges [8][2]int
	depth := 1
	ranges[0] = [2]int{openStart, openEnd}
	var overflow [][2]int

	for {
		lt, err := s.findByte('<')
		if err != nil {
			return 0, err
		}
		if err := s.validateEntities(s.buf[s.pos:lt]); err != nil {
			return 0, err
		}
		s.pos = lt
		if err := s.ensure(9); err != nil {
			return 0, err
		}
		if s.pos+1 >= s.end {
			return 0, io.ErrUnexpectedEOF
		}
		switch s.buf[s.pos+1] {
		case '/':
			innerEnd := s.pos
			s.pos += 2
			var top [2]int
			if depth <= len(ranges) {
				top = ranges[depth-1]
			} else {
				top = overflow[len(overflow)-1]
				overflow = overflow[:len(overflow)-1]
			}
			depth--
			if err := s.expectEndTagBytes(s.buf[top[0]:top[1]]); err != nil {
				return 0, err
			}
			if depth == 0 {
				return innerEnd, nil
			}
		case '!':
			if s.end-s.pos >= 4 && s.buf[s.pos+2] == '-' && s.buf[s.pos+3] == '-' {
				s.pos += 4
				if err := s.skipComment(); err != nil {
					return 0, err
				}
			} else if s.end-s.pos >= 9 && string(s.buf[s.pos:s.pos+9]) == "<![CDATA[" {
				s.pos += 9
				if _, _, err := s.readCDATA(); err != nil {
					return 0, err
				}
			} else {
				return 0, errors.New("unexpected declaration inside XML element")
			}
		case '?':
			s.pos += 2
			if err := s.skipPI(); err != nil {
				return 0, err
			}
		default:
			s.pos++
			nStart, nEnd, err := s.readXMLName()
			if err != nil {
				return 0, err
			}
			sc, err := s.scanAttributes(nil)
			if err != nil {
				return 0, err
			}
			if !sc {
				if depth < len(ranges) {
					ranges[depth] = [2]int{nStart, nEnd}
				} else {
					overflow = append(overflow, [2]int{nStart, nEnd})
				}
				depth++
			}
		}
	}
}

func (s *xmlScanner) scanProgrammeChildren(openStart, openEnd, innerStart int, prog *Programme) error {
	var title0, sub0, desc0, cat0 Text
	var titleCount, subCount, descCount, catCount int
	var extraTitles, extraSubs, extraDescs, extraCats []Text

	for {
		lt, err := s.findByte('<')
		if err != nil {
			return err
		}
		if err := s.validateEntities(s.buf[s.pos:lt]); err != nil {
			return err
		}
		s.pos = lt
		if err := s.ensure(9); err != nil {
			return err
		}
		if s.pos+1 >= s.end {
			return io.ErrUnexpectedEOF
		}
		switch s.buf[s.pos+1] {
		case '/':
			innerEnd := s.pos
			s.pos += 2
			if err := s.expectEndTagBytes(s.buf[openStart:openEnd]); err != nil {
				return err
			}
			prog.InnerXML = s.sliceString(innerStart, innerEnd)
			prog.Titles = finalizeTexts(s.arena, title0, titleCount, extraTitles)
			prog.SubTitles = finalizeTexts(s.arena, sub0, subCount, extraSubs)
			prog.Descriptions = finalizeTexts(s.arena, desc0, descCount, extraDescs)
			prog.Categories = finalizeTexts(s.arena, cat0, catCount, extraCats)
			return nil
		case '!':
			if s.end-s.pos >= 4 && s.buf[s.pos+2] == '-' && s.buf[s.pos+3] == '-' {
				s.pos += 4
				if err := s.skipComment(); err != nil {
					return err
				}
			} else if s.end-s.pos >= 9 && string(s.buf[s.pos:s.pos+9]) == "<![CDATA[" {
				s.pos += 9
				if _, _, err := s.readCDATA(); err != nil {
					return err
				}
			} else {
				return errors.New("unexpected declaration inside XML element")
			}
		case '?':
			s.pos += 2
			if err := s.skipPI(); err != nil {
				return err
			}
		default:
			s.pos++
			cStart, cEnd, err := s.readXMLName()
			if err != nil {
				return err
			}
			local := xmlLocalBytes(s.buf[cStart:cEnd])
			kind := 0
			switch string(local) {
			case "title":
				kind = 1
			case "sub-title":
				kind = 2
			case "desc":
				kind = 3
			case "category":
				kind = 4
			}
			if kind != 0 {
				var lang string
				sc, err := s.scanAttributes(func(attrLocal []byte, vStart, vEnd int) error {
					if string(attrLocal) == "lang" {
						v, err := s.unescapeRange(vStart, vEnd, true)
						lang = v
						return err
					}
					return s.validateEntities(s.buf[vStart:vEnd])
				})
				if err != nil {
					return err
				}
				var val string
				if !sc {
					val, err = s.readElementText(cStart, cEnd)
					if err != nil {
						return err
					}
				}
				t := Text{Lang: lang, Value: val}
				switch kind {
				case 1:
					if titleCount == 0 {
						title0 = t
					} else {
						extraTitles = append(extraTitles, t)
					}
					titleCount++
				case 2:
					if subCount == 0 {
						sub0 = t
					} else {
						extraSubs = append(extraSubs, t)
					}
					subCount++
				case 3:
					if descCount == 0 {
						desc0 = t
					} else {
						extraDescs = append(extraDescs, t)
					}
					descCount++
				case 4:
					if catCount == 0 {
						cat0 = t
					} else {
						extraCats = append(extraCats, t)
					}
					catCount++
				}
			} else {
				sc, err := s.scanAttributes(nil)
				if err != nil {
					return err
				}
				if !sc {
					if err := s.skipElementPinned(cStart, cEnd); err != nil {
						return err
					}
				}
			}
		}
	}
}

func finalizeTexts(arena *docArena, first Text, count int, extra []Text) []Text {
	switch count {
	case 0:
		return emptyTexts
	case 1:
		return arena.allocSingleText(first)
	default:
		out := make([]Text, 1+len(extra))
		out[0] = first
		copy(out[1:], extra)
		return out
	}
}

func finalizeIcons(arena *docArena, first Icon, count int, extra []Icon) []Icon {
	switch count {
	case 0:
		return emptyIcons
	case 1:
		return arena.allocSingleIcon(first)
	default:
		out := make([]Icon, 1+len(extra))
		out[0] = first
		copy(out[1:], extra)
		return out
	}
}

func finalizeURLs(arena *docArena, first string, count int, extra []string) []string {
	switch count {
	case 0:
		return nil
	case 1:
		return arena.allocSingleURL(first)
	default:
		out := make([]string, 1+len(extra))
		out[0] = first
		copy(out[1:], extra)
		return out
	}
}

func Marshal(doc *Document) ([]byte, error) {
	if doc == nil {
		return nil, fmt.Errorf("marshal XMLTV: nil document")
	}
	var buf bytes.Buffer
	buf.Grow(96 + len(doc.Channels)*160 + len(doc.Programmes)*256)
	writeDocumentBuffer(&buf, doc)
	return buf.Bytes(), nil
}

func WriteXML(w io.Writer, doc *Document) error {
	if doc == nil {
		return fmt.Errorf("marshal XMLTV: nil document")
	}
	if buf, ok := w.(*bytes.Buffer); ok {
		writeDocumentBuffer(buf, doc)
		return nil
	}
	var buf bytes.Buffer
	buf.Grow(96 + len(doc.Channels)*160 + len(doc.Programmes)*256)
	writeDocumentBuffer(&buf, doc)
	_, err := w.Write(buf.Bytes())
	return err
}

func writeDocumentBuffer(buf *bytes.Buffer, doc *Document) {
	writeDocumentOpen(buf, doc)
	for _, item := range doc.Channels {
		writeChannelXML(buf, item)
	}
	for _, item := range doc.Programmes {
		writeProgrammeXML(buf, item)
	}
	writeDocumentClose(buf, len(doc.Channels)+len(doc.Programmes) > 0)
}

func writeDocumentOpen(buf *bytes.Buffer, doc *Document) {
	buf.WriteString(xml.Header)
	buf.WriteString("<tv")
	writeOptionalAttr(buf, ` date="`, doc.Date)
	writeOptionalAttr(buf, ` source-info-url="`, doc.SourceInfoURL)
	writeOptionalAttr(buf, ` source-info-name="`, doc.SourceInfoName)
	writeOptionalAttr(buf, ` source-data-url="`, doc.SourceDataURL)
	writeOptionalAttr(buf, ` generator-info-name="`, doc.GeneratorInfoName)
	writeOptionalAttr(buf, ` generator-info-url="`, doc.GeneratorInfoURL)
	buf.WriteByte('>')
}

func writeDocumentClose(buf *bytes.Buffer, hasChildren bool) {
	if hasChildren {
		buf.WriteString("\n</tv>")
	} else {
		buf.WriteString("</tv>")
	}
}

func writeChannelXML(buf *bytes.Buffer, item Channel) {
	buf.WriteString("\n  <channel id=\"")
	writeEscapedXML(buf, item.ID)
	buf.WriteString("\">")
	if item.InnerXML != "" {
		buf.WriteString(item.InnerXML)
	} else {
		for _, value := range item.DisplayNames {
			writeTextElementXML(buf, "display-name", value)
		}
		for _, value := range item.Icons {
			buf.WriteString(`<icon src="`)
			writeEscapedXML(buf, value.Src)
			buf.WriteByte('"')
			writeOptionalAttr(buf, ` width="`, value.Width)
			writeOptionalAttr(buf, ` height="`, value.Height)
			buf.WriteString(`></icon>`)
		}
		for _, value := range item.URLs {
			buf.WriteString(`<url>`)
			writeEscapedXML(buf, value)
			buf.WriteString(`</url>`)
		}
	}
	buf.WriteString("</channel>")
}

func writeProgrammeXML(buf *bytes.Buffer, item Programme) {
	var tsBuf [20]byte
	buf.WriteString("\n  <programme start=\"")
	n := item.Start.formatInto(&tsBuf)
	writeEscapedXMLBytes(buf, tsBuf[:n])
	buf.WriteByte('"')
	if item.Stop != nil {
		buf.WriteString(` stop="`)
		n = item.Stop.formatInto(&tsBuf)
		writeEscapedXMLBytes(buf, tsBuf[:n])
		buf.WriteByte('"')
	}
	if item.PDCStart != nil {
		buf.WriteString(` pdc-start="`)
		n = item.PDCStart.formatInto(&tsBuf)
		writeEscapedXMLBytes(buf, tsBuf[:n])
		buf.WriteByte('"')
	}
	if item.VPSStart != nil {
		buf.WriteString(` vps-start="`)
		n = item.VPSStart.formatInto(&tsBuf)
		writeEscapedXMLBytes(buf, tsBuf[:n])
		buf.WriteByte('"')
	}
	buf.WriteString(` channel="`)
	writeEscapedXML(buf, item.Channel)
	buf.WriteByte('"')
	writeOptionalAttr(buf, ` showview="`, item.ShowView)
	writeOptionalAttr(buf, ` videoplus="`, item.VideoPlus)
	writeOptionalAttr(buf, ` clumpidx="`, item.ClumpIndex)
	buf.WriteByte('>')
	if item.InnerXML != "" {
		buf.WriteString(item.InnerXML)
	} else {
		for _, value := range item.Titles {
			writeTextElementXML(buf, "title", value)
		}
		for _, value := range item.SubTitles {
			writeTextElementXML(buf, "sub-title", value)
		}
		for _, value := range item.Descriptions {
			writeTextElementXML(buf, "desc", value)
		}
		for _, value := range item.Categories {
			writeTextElementXML(buf, "category", value)
		}
	}
	buf.WriteString("</programme>")
}

func writeTextElementXML(buf *bytes.Buffer, name string, value Text) {
	buf.WriteByte('<')
	buf.WriteString(name)
	writeOptionalAttr(buf, ` lang="`, value.Lang)
	buf.WriteByte('>')
	writeEscapedXML(buf, value.Value)
	buf.WriteString("</")
	buf.WriteString(name)
	buf.WriteByte('>')
}

func writeOptionalAttr(buf *bytes.Buffer, prefix, value string) {
	if value == "" {
		return
	}
	buf.WriteString(prefix)
	writeEscapedXML(buf, value)
	buf.WriteByte('"')
}

func needsXMLEscape(c byte) bool {
	return c < 0x20 || c == '&' || c == '<' || c == '>' || c == '"' || c == '\''
}

func writeEscapedXML(buf *bytes.Buffer, s string) {
	for i := 0; i < len(s); i++ {
		if needsXMLEscape(s[i]) {
			writeEscapedXMLSlow(buf, s, i)
			return
		}
	}
	buf.WriteString(s)
}

func writeEscapedXMLBytes(buf *bytes.Buffer, b []byte) {
	for _, c := range b {
		if needsXMLEscape(c) {
			writeEscapedXML(buf, string(b))
			return
		}
	}
	buf.Write(b)
}

func writeEscapedXMLSlow(buf *bytes.Buffer, s string, first int) {
	buf.WriteString(s[:first])
	last := first
	for i := first; i < len(s); {
		r, width := utf8.DecodeRuneInString(s[i:])
		var esc string
		switch r {
		case '"':
			esc = "&#34;"
		case '\'':
			esc = "&#39;"
		case '&':
			esc = "&amp;"
		case '<':
			esc = "&lt;"
		case '>':
			esc = "&gt;"
		case '\t':
			esc = "&#x9;"
		case '\n':
			esc = "&#xA;"
		case '\r':
			esc = "&#xD;"
		default:
			if !isValidXMLChar(r) {
				esc = "\uFFFD"
			}
		}
		if esc != "" {
			buf.WriteString(s[last:i])
			buf.WriteString(esc)
			i += width
			last = i
			continue
		}
		i += width
	}
	buf.WriteString(s[last:])
}

func isValidXMLChar(r rune) bool {
	return r == 0x09 || r == 0x0A || r == 0x0D ||
		(r >= 0x20 && r <= 0xD7FF) ||
		(r >= 0xE000 && r <= 0xFFFD) ||
		(r >= 0x10000 && r <= 0x10FFFF)
}

func parseTimestamp(value string, location *time.Location) (Timestamp, error) {
	trimmed := strings.TrimSpace(value)
	precision := 0
	for precision < len(trimmed) && isASCIIDigit(trimmed[precision]) {
		precision++
	}
	if precision != 8 && precision != 10 && precision != 12 && precision != 14 {
		return Timestamp{}, fmt.Errorf("invalid timestamp %q", value)
	}
	year := parse4Digits(trimmed[0], trimmed[1], trimmed[2], trimmed[3])
	month := parse2Digits(trimmed[4], trimmed[5])
	day := parse2Digits(trimmed[6], trimmed[7])
	if month < 1 || month > 12 || day < 1 || day > daysInMonth(year, month) {
		return Timestamp{}, fmt.Errorf("invalid timestamp %q", value)
	}
	hour, min, sec := 0, 0, 0
	if precision >= 10 {
		hour = parse2Digits(trimmed[8], trimmed[9])
		if hour > 23 {
			return Timestamp{}, fmt.Errorf("invalid timestamp %q", value)
		}
	}
	if precision >= 12 {
		min = parse2Digits(trimmed[10], trimmed[11])
		if min > 59 {
			return Timestamp{}, fmt.Errorf("invalid timestamp %q", value)
		}
	}
	if precision == 14 {
		sec = parse2Digits(trimmed[12], trimmed[13])
		if sec > 59 {
			return Timestamp{}, fmt.Errorf("invalid timestamp %q", value)
		}
	}
	remainder := trimmed[precision:]
	for len(remainder) > 0 && isASCIIWhitespace(remainder[0]) {
		remainder = remainder[1:]
	}
	if len(remainder) > 0 {
		offsetSec, ok := parseOffset(remainder)
		if !ok {
			return Timestamp{}, fmt.Errorf("invalid timestamp %q", value)
		}
		parsed := time.Date(year, time.Month(month), day, hour, min, sec, 0, fixedZoneFor(offsetSec))
		return Timestamp{
			Time:   parsed,
			Offset: internOffsetString(remainder, offsetSec),
			Raw:    value,
		}, nil
	}
	parsed := time.Date(year, time.Month(month), day, hour, min, sec, 0, location)
	_, seconds := parsed.Zone()
	return Timestamp{Time: parsed, Offset: formatOffset(seconds), Raw: value}, nil
}

func isCanonicalXMLTVTimestamp(raw string) bool {
	if len(raw) != 20 || raw[14] != ' ' || (raw[15] != '+' && raw[15] != '-') {
		return false
	}
	for i := range 14 {
		if !isASCIIDigit(raw[i]) {
			return false
		}
	}
	if !isASCIIDigit(raw[16]) || !isASCIIDigit(raw[17]) || !isASCIIDigit(raw[18]) || !isASCIIDigit(raw[19]) {
		return false
	}
	year := parse4Digits(raw[0], raw[1], raw[2], raw[3])
	month := parse2Digits(raw[4], raw[5])
	day := parse2Digits(raw[6], raw[7])
	hour := parse2Digits(raw[8], raw[9])
	min := parse2Digits(raw[10], raw[11])
	sec := parse2Digits(raw[12], raw[13])
	oh := parse2Digits(raw[16], raw[17])
	om := parse2Digits(raw[18], raw[19])
	return month >= 1 && month <= 12 &&
		day >= 1 && day <= daysInMonth(year, month) &&
		hour <= 23 && min <= 59 && sec <= 59 &&
		oh <= 23 && om <= 59
}

func daysInMonth(year, month int) int {
	switch month {
	case 1, 3, 5, 7, 8, 10, 12:
		return 31
	case 4, 6, 9, 11:
		return 30
	case 2:
		if year%4 == 0 && (year%100 != 0 || year%400 == 0) {
			return 29
		}
		return 28
	default:
		return 0
	}
}

func parse2Digits(a, b byte) int {
	return int(a-'0')*10 + int(b-'0')
}

func parse4Digits(a, b, c, d byte) int {
	return int(a-'0')*1000 + int(b-'0')*100 + int(c-'0')*10 + int(d-'0')
}

func put2Digits(dst []byte, v int) {
	dst[0] = byte('0' + (v/10)%10)
	dst[1] = byte('0' + v%10)
}

func put4Digits(dst []byte, v int) {
	if v < 0 {
		v = 0
	}
	dst[0] = byte('0' + (v/1000)%10)
	dst[1] = byte('0' + (v/100)%10)
	dst[2] = byte('0' + (v/10)%10)
	dst[3] = byte('0' + v%10)
}

func isASCIIDigit(value byte) bool {
	return value >= '0' && value <= '9'
}

func isASCIIWhitespace(value byte) bool {
	switch value {
	case ' ', '\t', '\n', '\f', '\r':
		return true
	default:
		return false
	}
}

func parseOffset(value string) (int, bool) {
	if len(value) != 5 || (value[0] != '+' && value[0] != '-') {
		return 0, false
	}
	if !isASCIIDigit(value[1]) || !isASCIIDigit(value[2]) || !isASCIIDigit(value[3]) || !isASCIIDigit(value[4]) {
		return 0, false
	}
	hours := parse2Digits(value[1], value[2])
	minutes := parse2Digits(value[3], value[4])
	if hours > 23 || minutes > 59 {
		return 0, false
	}
	seconds := hours*3600 + minutes*60
	if value[0] == '-' {
		seconds = -seconds
	}
	return seconds, true
}
