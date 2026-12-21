package cmaf

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"encoding/binary"
	"fmt"
	"io"
	"time"

	"github.com/Eyevinn/mp4ff/mp4"
)

const (
	fourccStyp = 0x73747970
	fourccSidx = 0x73696478
	fourccEmsg = 0x656d7367
	fourccMoof = 0x6d6f6f66
	fourccMdat = 0x6d646174
	fourccMfhd = 0x6d666864
	fourccPssh = 0x70737368
	fourccTraf = 0x74726166
	fourccTfhd = 0x74666864
	fourccTfdt = 0x74666474
	fourccTrun = 0x7472756e
	fourccSenc = 0x73656e63
	fourccSaiz = 0x7361697a
	fourccSaio = 0x7361696f
	fourccUuid = 0x75756964
	fourccSbgp = 0x73626770
	fourccSgpd = 0x73677064
	fourccSdtp = 0x73647470
	fourccSubs = 0x73756273
	fourccSeig = 0x73656967
	fourccSeam = 0x7365616d
)

var piffSencUUID = [16]byte{
	0xa2, 0x39, 0x4f, 0x52, 0x5a, 0x9b, 0x4f, 0x14,
	0xa2, 0x44, 0x6c, 0x42, 0x7c, 0x64, 0x8d, 0xf4,
}

type rawBoxSpan struct {
	start int
	end   int
	typ   uint32
}

type fastSegmentPlan struct {
	hasStyp          bool
	styp             rawBoxSpan
	emsgs            []rawBoxSpan
	events           []EventMessage
	moof             rawBoxSpan
	mdat             rawBoxSpan
	mfhd             rawBoxSpan
	traf             rawBoxSpan
	keptTraf         [8]rawBoxSpan
	keptTrafCount    int
	trunEntriesStart int
	trunEntryStride  int
	trunFlags        uint32
	sampleCount      uint32
	defaultDur       uint32
	defaultSize      uint32
	baseTime         uint64
	totalDuration    uint64
	sampleDataStart  int
	newMoofSize      int
	newTrafSize      int
	newDataOffset    int32
	clearSize        int
	hasSenc          bool
	sencEntriesStart int
	sencHasSub       bool
	perSampleIVSize  int
	tenc             *mp4.TencBox
	key              []byte
}

func (i *Init) tryFastPlan(raw []byte, keys KeySet) (fastSegmentPlan, bool, error) {
	var plan fastSegmentPlan
	if i == nil || len(raw) < 24 {
		return plan, false, nil
	}

	var ti mp4.DecryptTrackInfo
	for _, info := range i.di.TrackInfos {
		if info.TrackID == i.Track.ID {
			ti = info
			break
		}
	}

	if i.Track.Encrypted {
		key, ok := keys[i.Track.KID]
		if !ok {
			return plan, true, unsupportedf(ReasonMissingKey, "no key for kid %s", i.Track.KID)
		}
		if ti.Sinf == nil || ti.Sinf.Schm == nil || ti.Sinf.Schm.SchemeType != i.Track.Scheme ||
			ti.Sinf.Schi == nil || ti.Sinf.Schi.Tenc == nil {
			return plan, false, nil
		}
		plan.key = key
		plan.tenc = ti.Sinf.Schi.Tenc
		if i.Track.Scheme == "cbcs" && plan.tenc.DefaultSkipByteBlock != 0 && plan.tenc.DefaultCryptByteBlock == 0 {
			return plan, false, nil
		}
	} else if ti.Sinf != nil {
		return plan, false, nil
	}

	sawMoof := false
	sawMdat := false
	for pos := 0; pos < len(raw); {
		if len(raw)-pos < 8 {
			return plan, false, nil
		}
		size := uint64(binary.BigEndian.Uint32(raw[pos : pos+4]))
		if size < 8 || size > uint64(len(raw)-pos) {
			return plan, false, nil
		}
		typ := binary.BigEndian.Uint32(raw[pos+4 : pos+8])
		end := pos + int(size)
		switch typ {
		case fourccStyp:
			if sawMoof || plan.hasStyp {
				return plan, false, nil
			}
			plan.hasStyp = true
			plan.styp = rawBoxSpan{start: pos, end: end, typ: typ}
		case fourccSidx:
			if sawMoof {
				return plan, false, nil
			}
		case fourccEmsg:
			if sawMoof {
				return plan, false, nil
			}
			ev, ok := parseRawEmsg(raw[pos+8 : end])
			if !ok {
				return plan, false, nil
			}
			plan.emsgs = append(plan.emsgs, rawBoxSpan{start: pos, end: end, typ: typ})
			plan.events = append(plan.events, ev)
		case fourccMoof:
			if sawMoof {
				return plan, false, nil
			}
			sawMoof = true
			plan.moof = rawBoxSpan{start: pos, end: end, typ: typ}
		case fourccMdat:
			if !sawMoof || sawMdat || end != len(raw) {
				return plan, false, nil
			}
			sawMdat = true
			plan.mdat = rawBoxSpan{start: pos, end: end, typ: typ}
		default:
			return plan, false, nil
		}
		pos = end
	}
	if !sawMoof || !sawMdat {
		return plan, false, nil
	}

	removedMoof := 0
	sawMfhd := false
	sawTraf := false
	for pos := plan.moof.start + 8; pos < plan.moof.end; {
		if plan.moof.end-pos < 8 {
			return plan, false, nil
		}
		size := uint64(binary.BigEndian.Uint32(raw[pos : pos+4]))
		if size < 8 || size > uint64(plan.moof.end-pos) {
			return plan, false, nil
		}
		typ := binary.BigEndian.Uint32(raw[pos+4 : pos+8])
		end := pos + int(size)
		switch typ {
		case fourccMfhd:
			if sawMfhd || sawTraf || size != 16 {
				return plan, false, nil
			}
			sawMfhd = true
			plan.mfhd = rawBoxSpan{start: pos, end: end, typ: typ}
		case fourccPssh:
			if !i.Track.Encrypted {
				return plan, false, nil
			}
			removedMoof += int(size)
		case fourccTraf:
			if !sawMfhd || sawTraf {
				return plan, false, nil
			}
			sawTraf = true
			plan.traf = rawBoxSpan{start: pos, end: end, typ: typ}
		default:
			return plan, false, nil
		}
		pos = end
	}
	if !sawMfhd || !sawTraf {
		return plan, false, nil
	}

	removedTraf := 0
	sawTfhd := false
	sawTfdt := false
	sawTrun := false
	sawSdtp := false
	var sdtpSamples uint32
	var oldDataOffset int32
	var sencEnd int

	for pos := plan.traf.start + 8; pos < plan.traf.end; {
		if plan.traf.end-pos < 8 {
			return plan, false, nil
		}
		size := uint64(binary.BigEndian.Uint32(raw[pos : pos+4]))
		if size < 8 || size > uint64(plan.traf.end-pos) {
			return plan, false, nil
		}
		typ := binary.BigEndian.Uint32(raw[pos+4 : pos+8])
		end := pos + int(size)
		body := raw[pos+8 : end]

		switch typ {
		case fourccTfhd:
			if sawTfhd || len(body) < 8 || body[0] != 0 {
				return plan, false, nil
			}
			flags := uint32(body[1])<<16 | uint32(body[2])<<8 | uint32(body[3])
			if flags&0x01 != 0 || flags&0x010000 != 0 {
				return plan, false, nil
			}
			trackID := binary.BigEndian.Uint32(body[4:8])
			if trackID != i.Track.ID {
				return plan, false, nil
			}
			cursor := 8
			if flags&0x02 != 0 {
				cursor += 4
			}
			if flags&0x08 != 0 {
				if cursor+4 > len(body) {
					return plan, false, nil
				}
				plan.defaultDur = binary.BigEndian.Uint32(body[cursor : cursor+4])
				cursor += 4
			} else if ti.Trex != nil {
				plan.defaultDur = ti.Trex.DefaultSampleDuration
			}
			if flags&0x10 != 0 {
				if cursor+4 > len(body) {
					return plan, false, nil
				}
				plan.defaultSize = binary.BigEndian.Uint32(body[cursor : cursor+4])
				cursor += 4
			} else if ti.Trex != nil {
				plan.defaultSize = ti.Trex.DefaultSampleSize
			}
			if flags&0x20 != 0 {
				cursor += 4
			}
			if cursor != len(body) || plan.keptTrafCount >= len(plan.keptTraf) {
				return plan, false, nil
			}
			sawTfhd = true
			plan.keptTraf[plan.keptTrafCount] = rawBoxSpan{start: pos, end: end, typ: typ}
			plan.keptTrafCount++

		case fourccTfdt:
			if sawTfdt || len(body) < 8 {
				return plan, false, nil
			}
			if body[1] != 0 || body[2] != 0 || body[3] != 0 {
				return plan, false, nil
			}
			switch body[0] {
			case 0:
				if len(body) != 8 {
					return plan, false, nil
				}
				plan.baseTime = uint64(binary.BigEndian.Uint32(body[4:8]))
			case 1:
				if len(body) != 12 {
					return plan, false, nil
				}
				plan.baseTime = binary.BigEndian.Uint64(body[4:12])
			default:
				return plan, false, nil
			}
			if plan.keptTrafCount >= len(plan.keptTraf) {
				return plan, false, nil
			}
			sawTfdt = true
			plan.keptTraf[plan.keptTrafCount] = rawBoxSpan{start: pos, end: end, typ: typ}
			plan.keptTrafCount++

		case fourccTrun:
			if sawTrun || len(body) < 12 || (body[0] != 0 && body[0] != 1) {
				return plan, false, nil
			}
			flags := uint32(body[1])<<16 | uint32(body[2])<<8 | uint32(body[3])
			if flags&0x01 == 0 || (flags&0x04 != 0 && flags&0x400 != 0) {
				return plan, false, nil
			}
			if flags & ^uint32(0x0f05) != 0 {
				return plan, false, nil
			}
			plan.sampleCount = binary.BigEndian.Uint32(body[4:8])
			oldDataOffset = int32(binary.BigEndian.Uint32(body[8:12]))
			headerBytes := 12
			if flags&0x04 != 0 {
				headerBytes += 4
			}
			stride := 0
			if flags&0x100 != 0 {
				stride += 4
			}
			if flags&0x200 != 0 {
				stride += 4
			}
			if flags&0x400 != 0 {
				stride += 4
			}
			if flags&0x800 != 0 {
				stride += 4
			}
			expectedBody := uint64(headerBytes) + uint64(plan.sampleCount)*uint64(stride)
			if expectedBody != uint64(len(body)) || plan.keptTrafCount >= len(plan.keptTraf) {
				return plan, false, nil
			}
			sawTrun = true
			plan.trunFlags = flags
			plan.trunEntryStride = stride
			plan.trunEntriesStart = pos + 8 + headerBytes
			plan.keptTraf[plan.keptTrafCount] = rawBoxSpan{start: pos, end: end, typ: typ}
			plan.keptTrafCount++

		case fourccSaiz, fourccSaio:
			if !i.Track.Encrypted {
				return plan, false, nil
			}
			removedTraf += int(size)

		case fourccSenc:
			if !i.Track.Encrypted || plan.hasSenc || len(body) < 8 || body[0] != 0 {
				return plan, false, nil
			}
			sencFlags := uint32(body[1])<<16 | uint32(body[2])<<8 | uint32(body[3])
			if sencFlags & ^uint32(0x02) != 0 {
				return plan, false, nil
			}
			if binary.BigEndian.Uint32(body[4:8]) != 0 && sawTrun &&
				binary.BigEndian.Uint32(body[4:8]) != plan.sampleCount {
				return plan, false, nil
			}
			plan.hasSenc = true
			plan.sencHasSub = sencFlags&0x02 != 0
			plan.sencEntriesStart = pos + 16
			sencEnd = end
			removedTraf += int(size)

		case fourccUuid:
			if !i.Track.Encrypted || plan.hasSenc || len(body) < 24 ||
				[16]byte(body[:16]) != piffSencUUID || body[16] != 0 {
				return plan, false, nil
			}
			sencFlags := uint32(body[17])<<16 | uint32(body[18])<<8 | uint32(body[19])
			if sencFlags & ^uint32(0x02) != 0 {
				return plan, false, nil
			}
			plan.hasSenc = true
			plan.sencHasSub = sencFlags&0x02 != 0
			plan.sencEntriesStart = pos + 32
			sencEnd = end
			removedTraf += int(size)

		case fourccSbgp, fourccSgpd:
			if len(body) < 8 {
				return plan, false, nil
			}
			groupType := binary.BigEndian.Uint32(body[4:8])
			if groupType == fourccSeig || groupType == fourccSeam {
				if !i.Track.Encrypted {
					return plan, false, nil
				}
				removedTraf += int(size)
				break
			}
			return plan, false, nil

		case fourccSdtp:
			if sawSdtp || len(body) < 4 || body[0] != 0 || body[1] != 0 || body[2] != 0 || body[3] != 0 ||
				plan.keptTrafCount >= len(plan.keptTraf) {
				return plan, false, nil
			}
			sawSdtp = true
			sdtpSamples = uint32(len(body) - 4)
			plan.keptTraf[plan.keptTrafCount] = rawBoxSpan{start: pos, end: end, typ: typ}
			plan.keptTrafCount++

		case fourccSubs:
			return plan, false, nil

		default:
			return plan, false, nil
		}
		pos = end
	}

	if !sawTfhd || !sawTfdt || !sawTrun {
		return plan, false, nil
	}
	if sawSdtp && sdtpSamples != plan.sampleCount {
		return plan, false, nil
	}

	sampleStart := int64(plan.moof.start) + int64(oldDataOffset)
	if sampleStart < int64(plan.mdat.start+8) || sampleStart > int64(plan.mdat.end) {
		return plan, false, nil
	}
	plan.sampleDataStart = int(sampleStart)

	if i.Track.Encrypted {
		ivSize := int(plan.tenc.DefaultPerSampleIVSize)
		if !plan.hasSenc {
			if ivSize != 0 || len(plan.tenc.DefaultConstantIV) == 0 {
				return plan, false, nil
			}
		} else {
			sencCount := binary.BigEndian.Uint32(raw[plan.sencEntriesStart-4 : plan.sencEntriesStart])
			if sencCount != plan.sampleCount {
				return plan, false, nil
			}
			if ivSize != 0 && ivSize != 8 && ivSize != 16 {
				return plan, false, nil
			}
			if ivSize == 0 && len(plan.tenc.DefaultConstantIV) == 0 {
				return plan, false, nil
			}
		}
		plan.perSampleIVSize = ivSize
	}

	trunCursor := plan.trunEntriesStart
	sencCursor := plan.sencEntriesStart
	dataCursor := plan.sampleDataStart
	hasDur := plan.trunFlags&0x100 != 0
	hasSize := plan.trunFlags&0x200 != 0

	for range plan.sampleCount {
		entryPos := trunCursor
		dur := plan.defaultDur
		if hasDur {
			dur = binary.BigEndian.Uint32(raw[entryPos : entryPos+4])
			entryPos += 4
		}
		sampleSize := plan.defaultSize
		if hasSize {
			sampleSize = binary.BigEndian.Uint32(raw[entryPos : entryPos+4])
		}
		trunCursor += plan.trunEntryStride
		plan.totalDuration += uint64(dur)

		if uint64(sampleSize) > uint64(plan.mdat.end-dataCursor) {
			return plan, false, nil
		}

		if i.Track.Encrypted && plan.hasSenc {
			if sencEnd-sencCursor < plan.perSampleIVSize {
				return plan, false, nil
			}
			sencCursor += plan.perSampleIVSize
			if plan.sencHasSub {
				if sencEnd-sencCursor < 2 {
					return plan, false, nil
				}
				subCount := int(binary.BigEndian.Uint16(raw[sencCursor : sencCursor+2]))
				sencCursor += 2
				if sencEnd-sencCursor < subCount*6 {
					return plan, false, nil
				}
				var subOffset uint64
				limit := uint64(sampleSize)
				for range subCount {
					clearBytes := uint64(binary.BigEndian.Uint16(raw[sencCursor : sencCursor+2]))
					protBytes := uint64(binary.BigEndian.Uint32(raw[sencCursor+2 : sencCursor+6]))
					sencCursor += 6
					if clearBytes > limit-subOffset || protBytes > limit-subOffset-clearBytes {
						return plan, false, nil
					}
					subOffset += clearBytes + protBytes
				}
			}
		}
		dataCursor += int(sampleSize)
	}

	if i.Track.Encrypted && plan.hasSenc && sencCursor != sencEnd {
		return plan, false, nil
	}

	removedTotal := removedMoof + removedTraf
	if int64(oldDataOffset)-int64(removedTotal) < -2147483648 {
		return plan, false, nil
	}
	plan.newTrafSize = (plan.traf.end - plan.traf.start) - removedTraf
	plan.newMoofSize = (plan.moof.end - plan.moof.start) - removedTotal
	plan.newDataOffset = oldDataOffset - int32(removedTotal)
	stypLen := 0
	if plan.hasStyp {
		stypLen = plan.styp.end - plan.styp.start
	}
	emsgLen := 0
	for _, span := range plan.emsgs {
		emsgLen += span.end - span.start
	}
	plan.clearSize = stypLen + emsgLen + plan.newMoofSize + (plan.mdat.end - plan.mdat.start)
	return plan, true, nil
}

func (i *Init) executeFastDecryptInPlace(raw []byte, plan *fastSegmentPlan) error {
	if !i.Track.Encrypted || plan.sampleCount == 0 {
		return nil
	}
	block, err := i.aesBlock(plan.key)
	if err != nil {
		return err
	}

	var defaultIV [aes.BlockSize]byte
	if plan.tenc.DefaultConstantIV != nil {
		copy(defaultIV[:], plan.tenc.DefaultConstantIV)
	}

	trunCursor := plan.trunEntriesStart
	sencCursor := plan.sencEntriesStart
	dataCursor := plan.sampleDataStart
	hasDur := plan.trunFlags&0x100 != 0
	hasSize := plan.trunFlags&0x200 != 0

	switch i.Track.Scheme {
	case "cenc":
		var ctrStream cipher.Stream
		var ctrNextIV [aes.BlockSize]byte
		var ctrResidue int
		var ivBuf [aes.BlockSize]byte
		var scratch [aes.BlockSize]byte
		var fallbackStream cencStream
		fallbackStream.block = block

		for sampleIdx := uint32(0); sampleIdx < plan.sampleCount; sampleIdx++ {
			entryPos := trunCursor
			if hasDur {
				entryPos += 4
			}
			sampleSize := plan.defaultSize
			if hasSize {
				sampleSize = binary.BigEndian.Uint32(raw[entryPos : entryPos+4])
			}
			trunCursor += plan.trunEntryStride
			sampleData := raw[dataCursor : dataCursor+int(sampleSize)]
			dataCursor += int(sampleSize)

			iv := defaultIV
			var subStart int
			var subCount int
			protectedTotal := uint64(len(sampleData))

			if plan.hasSenc {
				if plan.perSampleIVSize > 0 {
					iv = [aes.BlockSize]byte{}
					copy(iv[:], raw[sencCursor:sencCursor+plan.perSampleIVSize])
					sencCursor += plan.perSampleIVSize
				}
				if plan.sencHasSub {
					subCount = int(binary.BigEndian.Uint16(raw[sencCursor : sencCursor+2]))
					sencCursor += 2
					subStart = sencCursor
					protectedTotal = 0
					for range subCount {
						protectedTotal += uint64(binary.BigEndian.Uint32(raw[sencCursor+2 : sencCursor+6]))
						sencCursor += 6
					}
				}
			}

			if protectedTotal == 0 {
				continue
			}

			blocks := (protectedTotal + aes.BlockSize - 1) / aes.BlockSize
			afterIV := addCENCCounter(iv, blocks)
			useCTR := false

			if ctrStream != nil && iv == ctrNextIV {
				if ctrResidue > 0 {
					clear(scratch[:ctrResidue])
					ctrStream.XORKeyStream(scratch[:ctrResidue], scratch[:ctrResidue])
					ctrResidue = 0
				}
				useCTR = true
			} else if protectedTotal >= 512 || (plan.hasSenc && plan.perSampleIVSize == 16 &&
				sampleIdx+1 < plan.sampleCount && peekNextFastIV(raw, sencCursor, 16) == afterIV) {
				ivBuf = iv
				ctrStream = cipher.NewCTR(block, ivBuf[:])
				ctrResidue = 0
				useCTR = true
			}

			if useCTR {
				if !plan.sencHasSub {
					ctrStream.XORKeyStream(sampleData, sampleData)
				} else {
					var offset uint64
					pos := subStart
					for range subCount {
						offset += uint64(binary.BigEndian.Uint16(raw[pos : pos+2]))
						prot := uint64(binary.BigEndian.Uint32(raw[pos+2 : pos+6]))
						pos += 6
						if prot > 0 {
							slice := sampleData[offset : offset+prot]
							ctrStream.XORKeyStream(slice, slice)
							offset += prot
						}
					}
				}
				ctrNextIV = afterIV
				ctrResidue = int((aes.BlockSize - (protectedTotal & (aes.BlockSize - 1))) & (aes.BlockSize - 1))
				continue
			}

			fallbackStream.counter = iv
			fallbackStream.used = 0
			fallbackStream.avail = 0
			if !plan.sencHasSub {
				fallbackStream.xor(sampleData)
				continue
			}
			var offset uint64
			pos := subStart
			for range subCount {
				offset += uint64(binary.BigEndian.Uint16(raw[pos : pos+2]))
				prot := uint64(binary.BigEndian.Uint32(raw[pos+2 : pos+6]))
				pos += 6
				if prot > 0 {
					fallbackStream.xor(sampleData[offset : offset+prot])
					offset += prot
				}
			}
		}

	case "cbcs":
		dec := cbcsDecrypter{init: i, key: plan.key, block: &block}
		for range plan.sampleCount {
			entryPos := trunCursor
			if hasDur {
				entryPos += 4
			}
			sampleSize := plan.defaultSize
			if hasSize {
				sampleSize = binary.BigEndian.Uint32(raw[entryPos : entryPos+4])
			}
			trunCursor += plan.trunEntryStride
			sampleData := raw[dataCursor : dataCursor+int(sampleSize)]
			dataCursor += int(sampleSize)

			iv := defaultIV
			var subStart int
			var subCount int
			if plan.hasSenc {
				if plan.perSampleIVSize > 0 {
					iv = [aes.BlockSize]byte{}
					copy(iv[:], raw[sencCursor:sencCursor+plan.perSampleIVSize])
					sencCursor += plan.perSampleIVSize
				}
				if plan.sencHasSub {
					subCount = int(binary.BigEndian.Uint16(raw[sencCursor : sencCursor+2]))
					sencCursor += 2
					subStart = sencCursor
					sencCursor += subCount * 6
				}
			}

			if !plan.sencHasSub {
				if err := dec.decryptRange(sampleData, iv, plan.tenc); err != nil {
					return err
				}
				continue
			}
			var offset uint64
			pos := subStart
			for range subCount {
				offset += uint64(binary.BigEndian.Uint16(raw[pos : pos+2]))
				prot := uint64(binary.BigEndian.Uint32(raw[pos+2 : pos+6]))
				pos += 6
				if prot > 0 {
					if err := dec.decryptRange(sampleData[offset:offset+prot], iv, plan.tenc); err != nil {
						return err
					}
				}
				offset += prot
			}
		}
	default:
		return fmt.Errorf("scheme type %s not supported", i.Track.Scheme)
	}
	return nil
}

func peekNextFastIV(raw []byte, pos int, size int) [aes.BlockSize]byte {
	var iv [aes.BlockSize]byte
	if pos+size <= len(raw) {
		copy(iv[:], raw[pos:pos+size])
	}
	return iv
}

func parseRawEmsg(body []byte) (EventMessage, bool) {
	if len(body) < 4 || body[1] != 0 || body[2] != 0 || body[3] != 0 {
		return EventMessage{}, false
	}
	ver := body[0]
	var ev EventMessage
	ev.Version = ver
	switch ver {
	case 0:
		rest := body[4:]
		nul1 := bytes.IndexByte(rest, 0)
		if nul1 < 0 {
			return EventMessage{}, false
		}
		ev.SchemeIDURI = string(rest[:nul1])
		rest = rest[nul1+1:]
		nul2 := bytes.IndexByte(rest, 0)
		if nul2 < 0 || len(rest[nul2+1:]) < 16 {
			return EventMessage{}, false
		}
		ev.Value = string(rest[:nul2])
		rest = rest[nul2+1:]
		ev.Timescale = binary.BigEndian.Uint32(rest[0:4])
		ev.PresentationTimeDelta = binary.BigEndian.Uint32(rest[4:8])
		ev.EventDuration = binary.BigEndian.Uint32(rest[8:12])
		ev.ID = binary.BigEndian.Uint32(rest[12:16])
		ev.MessageData = bytes.Clone(rest[16:])
		return ev, true
	case 1:
		if len(body) < 24 {
			return EventMessage{}, false
		}
		ev.Timescale = binary.BigEndian.Uint32(body[4:8])
		ev.PresentationTime = binary.BigEndian.Uint64(body[8:16])
		ev.EventDuration = binary.BigEndian.Uint32(body[16:20])
		ev.ID = binary.BigEndian.Uint32(body[20:24])
		rest := body[24:]
		nul1 := bytes.IndexByte(rest, 0)
		if nul1 < 0 {
			return EventMessage{}, false
		}
		ev.SchemeIDURI = string(rest[:nul1])
		rest = rest[nul1+1:]
		nul2 := bytes.IndexByte(rest, 0)
		if nul2 < 0 {
			return EventMessage{}, false
		}
		ev.Value = string(rest[:nul2])
		ev.MessageData = bytes.Clone(rest[nul2+1:])
		return ev, true
	default:
		return EventMessage{}, false
	}
}

func writeFastClearHeader(dst []byte, raw []byte, plan *fastSegmentPlan) int {
	out := 0
	if plan.hasStyp {
		out += copy(dst[out:], raw[plan.styp.start:plan.styp.end])
	}
	for _, span := range plan.emsgs {
		out += copy(dst[out:], raw[span.start:span.end])
	}
	binary.BigEndian.PutUint32(dst[out:out+4], uint32(plan.newMoofSize))
	binary.BigEndian.PutUint32(dst[out+4:out+8], fourccMoof)
	out += 8
	out += copy(dst[out:], raw[plan.mfhd.start:plan.mfhd.end])

	binary.BigEndian.PutUint32(dst[out:out+4], uint32(plan.newTrafSize))
	binary.BigEndian.PutUint32(dst[out+4:out+8], fourccTraf)
	out += 8

	for idx := 0; idx < plan.keptTrafCount; idx++ {
		span := plan.keptTraf[idx]
		n := copy(dst[out:], raw[span.start:span.end])
		if span.typ == fourccTrun {
			binary.BigEndian.PutUint32(dst[out+16:out+20], uint32(plan.newDataOffset))
		}
		out += n
	}
	return out
}

func (i *Init) tryFastDecryptReserved(raw []byte, keys KeySet, reserve func(int64) error) (*Segment, bool, error) {
	started := time.Now()
	plan, handled, err := i.tryFastPlan(raw, keys)
	if !handled {
		return nil, false, nil
	}
	if err != nil {
		return nil, true, err
	}
	if reserve != nil {
		if err := reserve(int64(plan.clearSize)); err != nil {
			return nil, true, err
		}
	}
	if err := i.executeFastDecryptInPlace(raw, &plan); err != nil {
		return nil, true, fmt.Errorf("decrypt segment (kid %s): %w", i.Track.KID, err)
	}
	decryptDuration := time.Since(started)
	mdatLen := plan.mdat.end - plan.mdat.start
	hdrSize := plan.clearSize - mdatLen
	var out []byte
	if hdrSize >= 0 && hdrSize <= plan.mdat.start && plan.clearSize <= len(raw) {
		var stackHdr [4096]byte
		var hdrBuf []byte
		if hdrSize <= len(stackHdr) {
			hdrBuf = stackHdr[:hdrSize]
		} else {
			hdrBuf = make([]byte, hdrSize)
		}
		writeFastClearHeader(hdrBuf, raw, &plan)
		copy(raw[:hdrSize], hdrBuf)
		if hdrSize != plan.mdat.start {
			copy(raw[hdrSize:plan.clearSize], raw[plan.mdat.start:plan.mdat.end])
		}
		out = raw[:plan.clearSize]
	} else {
		out = make([]byte, plan.clearSize)
		hdrLen := writeFastClearHeader(out, raw, &plan)
		copy(out[hdrLen:], raw[plan.mdat.start:plan.mdat.end])
	}
	return &Segment{
		Clear:           out,
		BaseTime:        plan.baseTime,
		Duration:        plan.totalDuration,
		Events:          plan.events,
		DecryptDuration: decryptDuration,
	}, true, nil
}

func (i *Init) tryFastDecryptTo(raw []byte, keys KeySet, dst io.Writer) (*Segment, bool, error) {
	started := time.Now()
	plan, handled, err := i.tryFastPlan(raw, keys)
	if !handled {
		return nil, false, nil
	}
	if err != nil {
		return nil, true, err
	}
	if err := i.executeFastDecryptInPlace(raw, &plan); err != nil {
		return nil, true, fmt.Errorf("decrypt segment (kid %s): %w", i.Track.KID, err)
	}
	decryptDuration := time.Since(started)

	hdrSize := plan.clearSize - (plan.mdat.end - plan.mdat.start)
	var stackHdr [4096]byte
	var hdrBuf []byte
	if hdrSize <= len(stackHdr) {
		hdrBuf = stackHdr[:hdrSize]
	} else {
		hdrBuf = make([]byte, hdrSize)
	}
	writeFastClearHeader(hdrBuf, raw, &plan)
	if _, err := dst.Write(hdrBuf); err != nil {
		return nil, true, fmt.Errorf("encode clear segment: %w", err)
	}
	if _, err := dst.Write(raw[plan.mdat.start:plan.mdat.end]); err != nil {
		return nil, true, fmt.Errorf("encode clear segment: %w", err)
	}
	return &Segment{
		BaseTime:        plan.baseTime,
		Duration:        plan.totalDuration,
		Events:          plan.events,
		DecryptDuration: decryptDuration,
	}, true, nil
}
