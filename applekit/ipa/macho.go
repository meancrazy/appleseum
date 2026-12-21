package ipa

import (
	"bytes"
	"crypto"
	"crypto/x509"
	"encoding/binary"
	"errors"
	"io"
	"time"

	"github.com/hyperion-cs/appleseum/applekit/internal/fairplay"
)

const (
	machoMagic32 = uint32(0xfeedface)
	machoMagic64 = uint32(0xfeedfacf)
	fatMagic32   = uint32(0xcafebabe)
	fatMagic64   = uint32(0xcafebabf)
	cpuTypeArm64 = uint32(0x0100000c)

	cmdSegment32     = uint32(0x1)
	cmdSegment64     = uint32(0x19)
	cmdCodeSignature = uint32(0x1d)
	cmdEncryption32  = uint32(0x21)
	cmdEncryption64  = uint32(0x2c)

	maxFatArches         = 32
	maxLoadCommands      = 4_096
	maxLoadCommandBytes  = 1_048_576
	maxCodeSignatureSize = 16_777_216
	segmentHeaderSize32  = 56
	segmentHeaderSize64  = 72
	sectionSize32        = 68
	sectionSize64        = 80
)

type machoLayout struct {
	cpuType      uint32
	cpuSubType   uint32
	hasSignature bool
	sigOffset    uint64
	sigSize      uint32
	cryptOff     uint32
	cryptSize    uint32
	cryptId      int
	textOff      uint32
	textSize     uint32
}

type machoPageSample struct {
	pageIndex uint32
	raw       []byte
	preHash   []byte
}

type machoVerifyProbe struct {
	cpuType       uint32
	cpuSubType    uint32
	sliceOffset   uint64
	cryptOff      uint32
	cryptSize     uint32
	cryptId       int
	hasPreEncrypt bool
	preHashAlgo   crypto.Hash
	cdPageSize    uint32
	pages         []machoPageSample
}

func readMachoSignatureInput(r io.Reader) (layout machoLayout, sliceOffset uint64, sampled map[uint32][]byte, sigBlob []byte, status CodeSignStatus, err error) {
	const fatArchSize = 20
	const fatArch64Size = 32
	var head [8]byte
	if _, err := io.ReadFull(r, head[:]); err != nil {
		return machoLayout{}, 0, nil, nil, "", err
	}
	pos := uint64(8)
	bigMagic := binary.BigEndian.Uint32(head[:4])
	if bigMagic == fatMagic32 || bigMagic == fatMagic64 {
		count := binary.BigEndian.Uint32(head[4:8])
		if count == 0 || count > maxFatArches {
			return machoLayout{}, 0, nil, nil, "", errors.New("ipa: invalid universal Mach-O header")
		}
		entrySize := fatArchSize
		if bigMagic == fatMagic64 {
			entrySize = fatArch64Size
		}
		table := make([]byte, int(count)*entrySize)
		if _, err := io.ReadFull(r, table); err != nil {
			return machoLayout{}, 0, nil, nil, "", err
		}
		pos += uint64(len(table))
		foundArm64 := false
		for i := range int(count) {
			entry := table[i*entrySize : (i+1)*entrySize]
			cpu := binary.BigEndian.Uint32(entry[:4])
			var off uint64
			if bigMagic == fatMagic64 {
				off = binary.BigEndian.Uint64(entry[8:16])
			} else {
				off = uint64(binary.BigEndian.Uint32(entry[8:12]))
			}
			if i == 0 || (cpu == cpuTypeArm64 && !foundArm64) {
				sliceOffset = off
				if cpu == cpuTypeArm64 {
					foundArm64 = true
				}
			}
		}
		if sliceOffset < pos || sliceOffset-pos > 1<<62 {
			return machoLayout{}, 0, nil, nil, "", errors.New("ipa: invalid universal Mach-O slice offset")
		}
		if err := skipStream(r, int64(sliceOffset-pos)); err != nil {
			return machoLayout{}, 0, nil, nil, "", err
		}
		if _, err := io.ReadFull(r, head[:]); err != nil {
			return machoLayout{}, 0, nil, nil, "", err
		}
	}

	layout, headerBuf, err := parseThinMachoLayout(r, head)
	if err != nil {
		return machoLayout{}, 0, nil, nil, "", err
	}
	slicePos := uint64(len(headerBuf))
	if !layout.hasSignature || layout.sigSize == 0 {
		return layout, sliceOffset, nil, nil, CodeSignUnsigned, nil
	}
	if uint64(layout.sigSize) > maxCodeSignatureSize || layout.sigOffset < slicePos {
		return layout, sliceOffset, nil, nil, CodeSignInvalid, nil
	}

	sampled, err = captureSamplePages(r, headerBuf, int64(slicePos), layout)
	if err != nil {
		return layout, sliceOffset, nil, nil, "", err
	}
	sigBlob = make([]byte, layout.sigSize)
	if _, err := io.ReadFull(r, sigBlob); err != nil {
		return layout, sliceOffset, nil, nil, "", err
	}
	return layout, sliceOffset, sampled, sigBlob, "", nil
}

func probeMachoSignature(r io.Reader) (*machoVerifyProbe, error) {
	layout, sliceOffset, sampled, sigBlob, _, err := readMachoSignatureInput(r)
	if err != nil || sigBlob == nil {
		return nil, err
	}
	slots, ok := parseSuperBlob(sigBlob)
	if !ok || len(slots.primaryCd) == 0 {
		return nil, nil
	}
	preCd, ok := parseCodeDirectory(slots.primaryCd)
	if !ok {
		return nil, nil
	}
	if !preCd.hasPreEncryptHashes && len(slots.altCd) > 0 {
		if parsedAlt, ok := parseCodeDirectory(slots.altCd); ok && parsedAlt.hasPreEncryptHashes {
			preCd = parsedAlt
		}
	}
	return buildVerifyProbe(layout, sliceOffset, preCd, sampled), nil
}

func inspectMachoSignature(r io.Reader, roots *x509.CertPool, hasCodeResources bool, profile parsedProfile, infoPlistRaw, codeResourcesRaw []byte, now time.Time) (CodeSignDetails, *machoVerifyProbe, error) {
	details := CodeSignDetails{
		HasCodeResources:       hasCodeResources,
		HasProvisioningProfile: profile.present,
	}
	applyProfileDetails(&details, profile, false, now)
	layout, sliceOffset, sampled, sigBlob, status, err := readMachoSignatureInput(r)
	if err != nil {
		return details, nil, err
	}
	details.CryptId = layout.cryptId
	if status != "" {
		details.Status = status
		return details, nil, nil
	}
	verified, probe := verifyCodeSignatureBlob(sigBlob, roots, hasCodeResources, profile, layout, sliceOffset, sampled, infoPlistRaw, codeResourcesRaw, now)
	return verified, probe, nil
}

func captureSamplePages(r io.Reader, headerBuf []byte, curSlicePos int64, layout machoLayout) (map[uint32][]byte, error) {
	sigLimit := layout.sigOffset
	targets := make([]uint32, 0, 4)
	addTarget := func(idx uint32) {
		if uint64(idx)*fairplay.PageSize >= sigLimit {
			return
		}
		for _, existing := range targets {
			if existing == idx {
				return
			}
		}
		targets = append(targets, idx)
	}

	addTarget(0)
	var codeStartPage uint32
	switch {
	case layout.cryptOff > 0 && layout.cryptOff%fairplay.PageSize == 0 && uint64(layout.cryptOff) < sigLimit:
		codeStartPage = layout.cryptOff / fairplay.PageSize
	case layout.textOff >= fairplay.PageSize && uint64(layout.textOff) < sigLimit:
		codeStartPage = layout.textOff / fairplay.PageSize
	case sigLimit > fairplay.PageSize:
		codeStartPage = 1
	}
	if codeStartPage > 0 {
		addTarget(codeStartPage)
		addTarget(codeStartPage + 1)
	}
	if sigLimit > 0 {
		lastIdx := (sigLimit - 1) / fairplay.PageSize
		if lastIdx <= uint64(^uint32(0)) {
			addTarget(uint32(lastIdx))
		}
	}

	// Sort up to 4 target indices ascending so we read sequentially in one pass.
	for i := 1; i < len(targets); i++ {
		for j := i; j > 0 && targets[j-1] > targets[j]; j-- {
			targets[j-1], targets[j] = targets[j], targets[j-1]
		}
	}

	captured := make(map[uint32][]byte, len(targets))
	headerLen := int64(len(headerBuf))
	sigLimit64 := int64(min(sigLimit, 1<<62))
	for _, idx := range targets {
		start := int64(idx) * fairplay.PageSize
		end := min(start+fairplay.PageSize, sigLimit64)
		if end <= start {
			continue
		}
		page := make([]byte, int(end-start))
		readStart := start
		if start < headerLen {
			copyEnd := min(end, headerLen)
			copy(page, headerBuf[int(start):int(copyEnd)])
			readStart = copyEnd
		}
		if readStart < end {
			if readStart > curSlicePos {
				if err := skipStream(r, readStart-curSlicePos); err != nil {
					return nil, err
				}
				curSlicePos = readStart
			}
			if _, err := io.ReadFull(r, page[int(readStart-start):]); err != nil {
				return nil, err
			}
			curSlicePos = end
		}
		captured[idx] = page
	}
	if sigLimit64 > curSlicePos {
		if err := skipStream(r, sigLimit64-curSlicePos); err != nil {
			return nil, err
		}
	}
	return captured, nil
}

func skipStream(r io.Reader, n int64) error {
	if n <= 0 {
		return nil
	}
	_, err := io.CopyN(io.Discard, r, n)
	return err
}

func parseThinMachoLayout(r io.Reader, head [8]byte) (machoLayout, []byte, error) {
	const headerTail32 = 20
	const headerTail64 = 24
	var layout machoLayout
	magic := binary.LittleEndian.Uint32(head[:4])
	is64 := false
	var tailLen int
	switch magic {
	case machoMagic32:
		tailLen = headerTail32
	case machoMagic64:
		tailLen = headerTail64
		is64 = true
	default:
		return layout, nil, errors.New("ipa: unsupported executable format")
	}
	rest := make([]byte, tailLen)
	if _, err := io.ReadFull(r, rest); err != nil {
		return layout, nil, err
	}
	layout.cpuType = binary.LittleEndian.Uint32(head[4:8])
	layout.cpuSubType = binary.LittleEndian.Uint32(rest[0:4])
	// Bytes 16..24 from Mach-O start are ncmds, sizeofcmds (at offset 8..16 of rest).
	ncmds := binary.LittleEndian.Uint32(rest[8:12])
	sizeofcmds := binary.LittleEndian.Uint32(rest[12:16])
	if ncmds > maxLoadCommands || sizeofcmds > maxLoadCommandBytes {
		return layout, nil, errors.New("ipa: invalid Mach-O load commands")
	}
	cmds := make([]byte, sizeofcmds)
	if _, err := io.ReadFull(r, cmds); err != nil {
		return layout, nil, err
	}
	for off, i := 0, uint32(0); i < ncmds; i++ {
		if len(cmds)-off < 8 {
			return layout, nil, errors.New("ipa: truncated Mach-O load command")
		}
		cmd := binary.LittleEndian.Uint32(cmds[off : off+4])
		cmdSize := binary.LittleEndian.Uint32(cmds[off+4 : off+8])
		if uint64(cmdSize) < 8 || uint64(cmdSize) > uint64(len(cmds)-off) {
			return layout, nil, errors.New("ipa: invalid Mach-O load command size")
		}
		size := int(cmdSize)
		body := cmds[off : off+size]
		switch cmd {
		case cmdCodeSignature:
			if len(body) >= 16 {
				layout.hasSignature = true
				layout.sigOffset = uint64(binary.LittleEndian.Uint32(body[8:12]))
				layout.sigSize = binary.LittleEndian.Uint32(body[12:16])
			}
		case cmdEncryption32, cmdEncryption64:
			if len(body) >= 20 {
				layout.cryptOff = binary.LittleEndian.Uint32(body[8:12])
				layout.cryptSize = binary.LittleEndian.Uint32(body[12:16])
				layout.cryptId = int(binary.LittleEndian.Uint32(body[16:20]))
			}
		case cmdSegment32:
			if !is64 && len(body) >= segmentHeaderSize32 && readNulString(body[8:24], 0) == "__TEXT" {
				nsects := binary.LittleEndian.Uint32(body[48:52])
				parseTextSectionOffset(body[segmentHeaderSize32:], nsects, sectionSize32, 40, 36, &layout)
			}
		case cmdSegment64:
			if is64 && len(body) >= segmentHeaderSize64 && readNulString(body[8:24], 0) == "__TEXT" {
				nsects := binary.LittleEndian.Uint32(body[64:68])
				parseTextSectionOffset(body[segmentHeaderSize64:], nsects, sectionSize64, 48, 40, &layout)
			}
		}
		off += size
	}
	headerBuf := make([]byte, 0, len(head)+len(rest)+len(cmds))
	headerBuf = append(headerBuf, head[:]...)
	headerBuf = append(headerBuf, rest...)
	headerBuf = append(headerBuf, cmds...)
	return layout, headerBuf, nil
}

func parseTextSectionOffset(sects []byte, nsects uint32, sectSize, offField, sizeField int, layout *machoLayout) {
	if uint64(nsects)*uint64(sectSize) > uint64(len(sects)) {
		return
	}
	for i := range int(nsects) {
		sect := sects[i*sectSize : (i+1)*sectSize]
		if readNulString(sect[:16], 0) == "__text" {
			layout.textOff = binary.LittleEndian.Uint32(sect[offField : offField+4])
			layout.textSize = binary.LittleEndian.Uint32(sect[sizeField : sizeField+4])
			return
		}
	}
}

func readNulString(buf []byte, offset uint32) string {
	if uint64(offset) >= uint64(len(buf)) {
		return ""
	}
	tail := buf[int(offset):]
	if end := bytes.IndexByte(tail, 0); end >= 0 {
		return string(tail[:end])
	}
	return string(tail)
}
