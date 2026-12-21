package cmaf

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/subtle"
	"encoding/binary"
	"fmt"

	"github.com/Eyevinn/mp4ff/mp4"
)

const (
	cencHWThresholdBytes = 1024
	cencKeystreamBlocks  = 8
)

type cbcIVSetter interface {
	SetIV([]byte)
}

func (i *Init) decryptProtectedWithKey(seg *mp4.MediaSegment, key []byte, scheme string) error {
	for _, frag := range seg.Fragments {
		for _, traf := range frag.Moof.Trafs {
			hasSenc, _ := traf.ContainsSencBox()
			if hasSenc && decryptTrackInfo(i.di, traf.Tfhd.TrackID).Sinf == nil {
				return fmt.Errorf("no decrypt info for trackID=%d which has senc box", traf.Tfhd.TrackID)
			}
		}
	}

	var block cipher.Block
	var samples []mp4.FullSample
	for _, frag := range seg.Fragments {
		var removed uint64
		for _, traf := range frag.Moof.Trafs {
			ti := decryptTrackInfo(i.di, traf.Tfhd.TrackID)
			if ti.Sinf == nil {
				continue
			}
			if ti.Sinf.Schm.SchemeType != scheme {
				return fmt.Errorf("scheme type %s not supported", ti.Sinf.Schm.SchemeType)
			}
			tenc := ti.Sinf.Schi.Tenc
			hasSenc, parsed := traf.ContainsSencBox()
			if !hasSenc && (tenc == nil || tenc.DefaultPerSampleIVSize != 0 || len(tenc.DefaultConstantIV) == 0) {
				return fmt.Errorf("no senc box in traf")
			}
			if hasSenc && !parsed {
				if err := traf.ParseReadSenc(tenc.DefaultPerSampleIVSize, frag.Moof.StartPos); err != nil {
					return fmt.Errorf("parseReadSenc: %w", err)
				}
			}

			var err error
			samples, err = frag.AppendFullSamples(samples[:0], ti.Trex)
			if err != nil {
				return err
			}
			var senc *mp4.SencBox
			switch {
			case traf.Senc != nil:
				senc = traf.Senc
			case traf.UUIDSenc != nil:
				senc = traf.UUIDSenc.Senc
			}
			switch scheme {
			case "cenc":
				if len(samples) > 0 && block == nil {
					block, err = i.aesBlock(key)
					if err != nil {
						return err
					}
				}
				err = decryptCENCSamples(block, samples, tenc, senc)
			case "cbcs":
				err = i.decryptCBCSSamples(&block, key, samples, tenc, senc)
			default:
				err = fmt.Errorf("scheme type %s not supported", scheme)
			}
			if err != nil {
				return err
			}
			removed += traf.RemoveEncryptionBoxes()
		}

		_, psshBytes := frag.Moof.RemovePsshs()
		removed += psshBytes
		for _, traf := range frag.Moof.Trafs {
			for _, trun := range traf.Truns {
				trun.DataOffset -= int32(removed)
			}
		}
		if frag.Mdat.StartPos > frag.Moof.StartPos {
			frag.Mdat.StartPos -= removed
		}
	}
	if len(seg.Sidxs) > 0 {
		seg.Sidx = nil
		seg.Sidxs = nil
	}
	return nil
}

func decryptTrackInfo(di mp4.DecryptInfo, trackID uint32) mp4.DecryptTrackInfo {
	for _, ti := range di.TrackInfos {
		if ti.TrackID == trackID {
			return ti
		}
	}
	return mp4.DecryptTrackInfo{}
}

func sampleIV(index int, sampleCount int, defaultIV []byte, senc *mp4.SencBox) [aes.BlockSize]byte {
	var iv [aes.BlockSize]byte
	if defaultIV != nil {
		copy(iv[:], defaultIV)
	}
	if senc != nil && len(senc.IVs) == sampleCount {
		if len(senc.IVs[index]) < len(iv) {
			clear(iv[:])
		}
		copy(iv[:], senc.IVs[index])
	}
	return iv
}

func validateSubSamples(sampleLen int, patterns []mp4.SubSamplePattern) (uint64, error) {
	if len(patterns) == 0 {
		return uint64(sampleLen), nil
	}
	limit := uint64(sampleLen)
	var offset uint64
	var protectedTotal uint64
	for _, pattern := range patterns {
		clearBytes := uint64(pattern.BytesOfClearData)
		protBytes := uint64(pattern.BytesOfProtectedData)
		if clearBytes > limit-offset || protBytes > limit-offset-clearBytes {
			return 0, unsupportedf(ReasonMalformed, "subsample exceeds sample size")
		}
		offset += clearBytes + protBytes
		protectedTotal += protBytes
	}
	return protectedTotal, nil
}

func decryptCENCSamples(block cipher.Block, samples []mp4.FullSample, tenc *mp4.TencBox, senc *mp4.SencBox) error {
	var defaultIV []byte
	if tenc != nil {
		defaultIV = tenc.DefaultConstantIV
	}
	hasSubSamples := senc != nil && len(senc.SubSamples) != 0
	if hasSubSamples && len(senc.SubSamples) < len(samples) {
		return unsupportedf(ReasonMalformed, "senc subsamples count mismatch")
	}

	var ctrStream cipher.Stream
	var ctrNextIV [aes.BlockSize]byte
	var ctrResidue int
	var ivBuf [aes.BlockSize]byte
	var scratch [aes.BlockSize]byte
	var fallbackStream cencStream
	fallbackStream.block = block

	for index := range samples {
		iv := sampleIV(index, len(samples), defaultIV, senc)
		var patterns []mp4.SubSamplePattern
		if hasSubSamples {
			patterns = senc.SubSamples[index]
		}
		data := samples[index].Data
		protectedTotal, err := validateSubSamples(len(data), patterns)
		if err != nil {
			return err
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
		} else if protectedTotal >= cencHWThresholdBytes ||
			(index+1 < len(samples) && sampleIV(index+1, len(samples), defaultIV, senc) == afterIV) {
			ivBuf = iv
			ctrStream = cipher.NewCTR(block, ivBuf[:])
			ctrResidue = 0
			useCTR = true
		}

		if useCTR {
			if len(patterns) == 0 {
				ctrStream.XORKeyStream(data, data)
			} else {
				var offset uint64
				for _, pattern := range patterns {
					offset += uint64(pattern.BytesOfClearData)
					prot := uint64(pattern.BytesOfProtectedData)
					if prot > 0 {
						slice := data[offset : offset+prot]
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
		if len(patterns) == 0 {
			fallbackStream.xor(data)
			continue
		}
		var offset uint64
		for _, pattern := range patterns {
			offset += uint64(pattern.BytesOfClearData)
			prot := uint64(pattern.BytesOfProtectedData)
			if prot > 0 {
				fallbackStream.xor(data[offset : offset+prot])
				offset += prot
			}
		}
	}
	return nil
}

type cencStream struct {
	block     cipher.Block
	counter   [aes.BlockSize]byte
	keystream [cencKeystreamBlocks * aes.BlockSize]byte
	used      int
	avail     int
}

func (s *cencStream) xor(data []byte) {
	if s.used < s.avail {
		n := subtle.XORBytes(data, data, s.keystream[s.used:s.avail])
		data = data[n:]
		s.used += n
	}
	for len(data) > 0 {
		blocks := min(cencKeystreamBlocks, (len(data)+aes.BlockSize-1)/aes.BlockSize)
		for b := range blocks {
			s.block.Encrypt(s.keystream[b*aes.BlockSize:(b+1)*aes.BlockSize], s.counter[:])
			incrementCENCCounter(&s.counter)
		}
		s.avail = blocks * aes.BlockSize
		n := subtle.XORBytes(data, data, s.keystream[:s.avail])
		data = data[n:]
		s.used = n
	}
}

func incrementCENCCounter(counter *[aes.BlockSize]byte) {
	lo := binary.BigEndian.Uint64(counter[8:]) + 1
	binary.BigEndian.PutUint64(counter[8:], lo)
	if lo == 0 {
		hi := binary.BigEndian.Uint64(counter[:8]) + 1
		binary.BigEndian.PutUint64(counter[:8], hi)
	}
}

func addCENCCounter(counter [aes.BlockSize]byte, blocks uint64) [aes.BlockSize]byte {
	lo := binary.BigEndian.Uint64(counter[8:])
	sum := lo + blocks
	binary.BigEndian.PutUint64(counter[8:], sum)
	if sum < lo {
		hi := binary.BigEndian.Uint64(counter[:8]) + 1
		binary.BigEndian.PutUint64(counter[:8], hi)
	}
	return counter
}

type cbcsDecrypter struct {
	init   *Init
	key    []byte
	block  *cipher.Block
	cbc    cipher.BlockMode
	setter cbcIVSetter
	ivBuf  [aes.BlockSize]byte
}

func (d *cbcsDecrypter) prepareIV(iv [aes.BlockSize]byte) error {
	if *d.block == nil {
		created, err := d.init.aesBlock(d.key)
		if err != nil {
			return err
		}
		*d.block = created
	}
	d.ivBuf = iv
	if d.cbc == nil {
		d.cbc = cipher.NewCBCDecrypter(*d.block, d.ivBuf[:])
		d.setter, _ = d.cbc.(cbcIVSetter)
		return nil
	}
	if d.setter != nil {
		d.setter.SetIV(d.ivBuf[:])
	} else {
		d.cbc = cipher.NewCBCDecrypter(*d.block, d.ivBuf[:])
	}
	return nil
}

func (d *cbcsDecrypter) decryptRange(data []byte, iv [aes.BlockSize]byte, tenc *mp4.TencBox) error {
	cryptBytes := int(tenc.DefaultCryptByteBlock) * aes.BlockSize
	skipBytes := int(tenc.DefaultSkipByteBlock) * aes.BlockSize
	if skipBytes == 0 {
		if err := d.prepareIV(iv); err != nil {
			return err
		}
		full := len(data) &^ (aes.BlockSize - 1)
		if full > 0 {
			d.cbc.CryptBlocks(data[:full], data[:full])
		}
		return nil
	}
	if cryptBytes == 0 {
		return fmt.Errorf("cbcs crypt block is zero while skip block is non-zero")
	}
	if err := d.prepareIV(iv); err != nil {
		return err
	}
	for offset := 0; len(data)-offset >= cryptBytes; {
		stripe := data[offset : offset+cryptBytes]
		d.cbc.CryptBlocks(stripe, stripe)
		offset += cryptBytes
		if len(data)-offset < skipBytes {
			break
		}
		offset += skipBytes
	}
	return nil
}

func (i *Init) decryptCBCSSamples(
	block *cipher.Block,
	key []byte,
	samples []mp4.FullSample,
	tenc *mp4.TencBox,
	senc *mp4.SencBox,
) error {
	var defaultIV []byte
	if tenc != nil {
		defaultIV = tenc.DefaultConstantIV
	}
	hasSubSamples := senc != nil && len(senc.SubSamples) != 0
	if hasSubSamples && len(senc.SubSamples) < len(samples) {
		return unsupportedf(ReasonMalformed, "senc subsamples count mismatch")
	}

	dec := cbcsDecrypter{init: i, key: key, block: block}
	for index := range samples {
		iv := sampleIV(index, len(samples), defaultIV, senc)
		var patterns []mp4.SubSamplePattern
		if hasSubSamples {
			patterns = senc.SubSamples[index]
		}
		data := samples[index].Data
		if _, err := validateSubSamples(len(data), patterns); err != nil {
			return err
		}
		if len(patterns) == 0 {
			if err := dec.decryptRange(data, iv, tenc); err != nil {
				return err
			}
			continue
		}
		var offset uint64
		for _, pattern := range patterns {
			offset += uint64(pattern.BytesOfClearData)
			prot := uint64(pattern.BytesOfProtectedData)
			if prot > 0 {
				if err := dec.decryptRange(data[offset:offset+prot], iv, tenc); err != nil {
					return err
				}
			}
			offset += prot
		}
	}
	return nil
}
