package ipa

import (
	"archive/zip"
	"cmp"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"io"
	"math"
	"os"
	"slices"
	"time"

	"github.com/hyperion-cs/appleseum/applekit/internal/zipnorm"
)

const (
	zip64Limit32 = 4_294_967_295
	zip64Limit16 = 65_535
)

const (
	zipLocalFileHeaderSig  = 0x04034b50
	zipCentralDirHeaderSig = 0x02014b50
	zipEocdSig             = 0x06054b50
	zip64EocdSig           = 0x06064b50
	zip64EocdLocatorSig    = 0x07064b50
	zip64ExtraTag          = 0x0001
	zipFlagUtf8            = 0x0800
	zipVersionDef          = 20
	zipVersion64           = 45
	zipEocdMinBytes        = 22
	zip64EocdBytes         = 56
	zip64LocatorBytes      = 20
	zipMaxEocdSearchBytes  = 65_557
	zipMaxCentralDirBytes  = 134_217_728
	zipExternalFileMode    = 0x81a40000
)

var (
	// ErrOverlayNotTailContiguous reports that entries slated for removal or replacement are followed by kept entries.
	ErrOverlayNotTailContiguous = errors.New("ipa: replaced entries are not contiguous at ZIP tail")
)

// OverlayEntry describes one virtual file stored uncompressed at the tail of a ZipOverlay.
type OverlayEntry struct {
	Name string
	Body []byte
}

// ZipOverlay streams an existing IPA on disk while virtually replacing tail entries without copying the archive.
type ZipOverlay struct {
	file      *os.File
	prefixEnd int64
	tail      []byte
	modTime   time.Time
	offset    int64
}

type zipCdEntry struct {
	name        string
	localOffset int64
	raw         []byte
}

type zipIndex struct {
	entries  []zipCdEntry
	cdOffset int64
	cdSize   int64
	modTime  time.Time
}

// OpenZipOverlay creates a zero-copy io.ReadSeeker that drops removeNames from the ZIP tail
// and appends addEntries followed by a rebuilt Central Directory and EOCD.
func OpenZipOverlay(ipaPath string, removeNames []string, addEntries []OverlayEntry) (*ZipOverlay, error) {
	file, err := os.Open(ipaPath)
	if err != nil {
		return nil, err
	}
	stat, err := file.Stat()
	if err != nil {
		file.Close()
		return nil, err
	}
	idx, err := readZipIndex(file, stat.Size(), stat.ModTime())
	if err != nil {
		file.Close()
		return nil, err
	}
	removeSet := make(map[string]bool, len(removeNames)+len(addEntries))
	for _, name := range removeNames {
		removeSet[name] = true
	}
	for _, entry := range addEntries {
		removeSet[entry.Name] = true
	}
	prefixEnd, kept, err := computeTailSplit(idx, removeSet)
	if err != nil {
		file.Close()
		return nil, err
	}
	tail, err := buildZipTail(prefixEnd, kept, addEntries, stat.ModTime())
	if err != nil {
		file.Close()
		return nil, err
	}
	return &ZipOverlay{
		file:      file,
		prefixEnd: prefixEnd,
		tail:      tail,
		modTime:   stat.ModTime(),
	}, nil
}

// isTailZipEntry reports whether entryName has the largest local header offset in ipaPath,
// reading only the Central Directory in one pass instead of calling DataOffset per entry.
func isTailZipEntry(ipaPath, entryName string) (bool, error) {
	file, err := os.Open(ipaPath)
	if err != nil {
		return false, err
	}
	defer file.Close()

	stat, err := file.Stat()
	if err != nil {
		return false, err
	}
	idx, err := readZipIndex(file, stat.Size(), stat.ModTime())
	if err != nil {
		return false, err
	}
	var maxOff int64 = -1
	var targetOff int64 = -1
	found := false
	for _, entry := range idx.entries {
		if entry.localOffset > maxOff {
			maxOff = entry.localOffset
		}
		if entry.name == entryName {
			targetOff = entry.localOffset
			found = true
		}
	}
	return found && targetOff == maxOff, nil
}

// OpenSinfOverlay returns a zero-copy virtual IPA archive that hides AppleseumManifest.json
// and exposes the supplied synthesized .sinf entries at the ZIP tail.
func OpenSinfOverlay(ipaPath string, sinfs map[string][]byte) (*ZipOverlay, error) {
	entries := make([]OverlayEntry, 0, len(sinfs))
	for sinfPath, body := range sinfs {
		entries = append(entries, OverlayEntry{Name: sinfPath, Body: body})
	}
	slices.SortFunc(entries, func(a, b OverlayEntry) int {
		return cmp.Compare(a.Name, b.Name)
	})
	return OpenZipOverlay(ipaPath, []string{PortableManifestFilename}, entries)
}

// Size returns the exact total byte length of the virtual IPA.
func (o *ZipOverlay) Size() int64 {
	return o.prefixEnd + int64(len(o.tail))
}

// ModTime returns the underlying archive's modification timestamp.
func (o *ZipOverlay) ModTime() time.Time {
	return o.modTime
}

// Close closes the underlying file handle.
func (o *ZipOverlay) Close() error {
	if o == nil || o.file == nil {
		return nil
	}
	err := o.file.Close()
	o.file = nil
	clear(o.tail)
	o.tail = nil
	return err
}

// Read reads from the virtual overlay across the prefix/tail boundary.
func (o *ZipOverlay) Read(p []byte) (int, error) {
	if o == nil || o.file == nil {
		return 0, os.ErrClosed
	}
	if len(p) == 0 {
		return 0, nil
	}
	total := o.Size()
	if o.offset >= total {
		return 0, io.EOF
	}
	readTotal := 0
	if o.offset < o.prefixEnd {
		avail := o.prefixEnd - o.offset
		chunk := p
		if int64(len(chunk)) > avail {
			chunk = chunk[:avail]
		}
		n, err := o.file.ReadAt(chunk, o.offset)
		o.offset += int64(n)
		readTotal += n
		if errors.Is(err, io.EOF) {
			if n < len(chunk) {
				return readTotal, io.ErrUnexpectedEOF
			}
			err = nil
		}
		if err != nil {
			return readTotal, err
		}
		if int64(len(chunk)) == int64(len(p)) {
			if o.offset >= total {
				return readTotal, io.EOF
			}
			return readTotal, nil
		}
		p = p[n:]
	}
	tailOff := o.offset - o.prefixEnd
	if tailOff < int64(len(o.tail)) && len(p) > 0 {
		n := copy(p, o.tail[tailOff:])
		o.offset += int64(n)
		readTotal += n
	}
	if o.offset >= total && readTotal == 0 {
		return 0, io.EOF
	}
	return readTotal, nil
}

// Seek implements io.Seeker over the virtual archive size.
func (o *ZipOverlay) Seek(offset int64, whence int) (int64, error) {
	if o == nil || o.file == nil {
		return 0, os.ErrClosed
	}
	var next int64
	switch whence {
	case io.SeekStart:
		next = offset
	case io.SeekCurrent:
		next = o.offset + offset
	case io.SeekEnd:
		next = o.Size() + offset
	default:
		return 0, errors.New("ipa: invalid seek whence")
	}
	if next < 0 {
		return 0, errors.New("ipa: negative seek offset")
	}
	o.offset = next
	return next, nil
}

func readZipIndex(file *os.File, fileSize int64, modTime time.Time) (zipIndex, error) {
	if fileSize < zipEocdMinBytes {
		return zipIndex{}, errors.New("ipa: file too small for ZIP")
	}
	searchLen := min(fileSize, int64(zipMaxEocdSearchBytes))
	buf := make([]byte, searchLen)
	if _, err := file.ReadAt(buf, fileSize-searchLen); err != nil && !errors.Is(err, io.EOF) {
		return zipIndex{}, err
	}
	eocdPos := -1
	for i := len(buf) - zipEocdMinBytes; i >= 0; i-- {
		if binary.LittleEndian.Uint32(buf[i:i+4]) == zipEocdSig {
			commentLen := int(binary.LittleEndian.Uint16(buf[i+20 : i+22]))
			if i+zipEocdMinBytes+commentLen == len(buf) {
				eocdPos = i
				break
			}
		}
	}
	if eocdPos < 0 {
		return zipIndex{}, errors.New("ipa: ZIP EOCD not found")
	}
	eocdFileOff := fileSize - searchLen + int64(eocdPos)
	eocd := buf[eocdPos:]

	diskNum := binary.LittleEndian.Uint16(eocd[4:6])
	cdDisk := binary.LittleEndian.Uint16(eocd[6:8])
	entriesTotal := uint64(binary.LittleEndian.Uint16(eocd[10:12]))
	cdSize := uint64(binary.LittleEndian.Uint32(eocd[12:16]))
	cdOffset := uint64(binary.LittleEndian.Uint32(eocd[16:20]))

	usedZip64 := false
	if eocdFileOff >= zip64LocatorBytes {
		var loc [zip64LocatorBytes]byte
		if _, err := file.ReadAt(loc[:], eocdFileOff-zip64LocatorBytes); err == nil &&
			binary.LittleEndian.Uint32(loc[0:4]) == zip64EocdLocatorSig {
			z64OffU := binary.LittleEndian.Uint64(loc[8:16])
			maxZ64Off := uint64(eocdFileOff - zip64LocatorBytes)
			if z64OffU > maxZ64Off || uint64(zip64EocdBytes) > maxZ64Off-z64OffU {
				return zipIndex{}, errors.New("ipa: invalid ZIP64 EOCD locator offset")
			}
			var z64 [zip64EocdBytes]byte
			if _, err := file.ReadAt(z64[:], int64(z64OffU)); err != nil {
				return zipIndex{}, err
			}
			if binary.LittleEndian.Uint32(z64[0:4]) != zip64EocdSig {
				return zipIndex{}, errors.New("ipa: invalid ZIP64 EOCD signature")
			}
			if binary.LittleEndian.Uint32(z64[16:20]) != 0 || binary.LittleEndian.Uint32(z64[20:24]) != 0 {
				return zipIndex{}, errors.New("ipa: multi-disk ZIP archives are not supported")
			}
			entriesTotal = binary.LittleEndian.Uint64(z64[32:40])
			cdSize = binary.LittleEndian.Uint64(z64[40:48])
			cdOffset = binary.LittleEndian.Uint64(z64[48:56])
			usedZip64 = true
		}
	}
	if !usedZip64 && (diskNum != 0 || cdDisk != 0) {
		return zipIndex{}, errors.New("ipa: multi-disk ZIP archives are not supported")
	}

	if cdSize > zipMaxCentralDirBytes || cdOffset > uint64(eocdFileOff) || cdSize > uint64(eocdFileOff)-cdOffset {
		return zipIndex{}, errors.New("ipa: invalid ZIP Central Directory bounds")
	}
	cdBuf := make([]byte, cdSize)
	if _, err := file.ReadAt(cdBuf, int64(cdOffset)); err != nil {
		return zipIndex{}, err
	}

	entries := make([]zipCdEntry, 0, min(entriesTotal, 4_096))
	pos := 0
	for pos < len(cdBuf) {
		if len(cdBuf)-pos < 46 || binary.LittleEndian.Uint32(cdBuf[pos:pos+4]) != zipCentralDirHeaderSig {
			return zipIndex{}, errors.New("ipa: invalid ZIP Central Directory header")
		}
		nameLen := int(binary.LittleEndian.Uint16(cdBuf[pos+28 : pos+30]))
		extraLen := int(binary.LittleEndian.Uint16(cdBuf[pos+30 : pos+32]))
		commentLen := int(binary.LittleEndian.Uint16(cdBuf[pos+32 : pos+34]))
		totalLen := 46 + nameLen + extraLen + commentLen
		if pos+totalLen > len(cdBuf) {
			return zipIndex{}, errors.New("ipa: truncated ZIP Central Directory entry")
		}
		name := string(cdBuf[pos+46 : pos+46+nameLen])
		uncomp32 := binary.LittleEndian.Uint32(cdBuf[pos+24 : pos+28])
		comp32 := binary.LittleEndian.Uint32(cdBuf[pos+20 : pos+24])
		locOff := uint64(binary.LittleEndian.Uint32(cdBuf[pos+42 : pos+46]))
		if locOff == zip64Limit32 {
			resolved, ok := resolveZip64Offset(cdBuf[pos+46+nameLen:pos+46+nameLen+extraLen], uncomp32 == zip64Limit32, comp32 == zip64Limit32)
			if !ok {
				return zipIndex{}, errors.New("ipa: missing ZIP64 local offset")
			}
			locOff = resolved
		}
		if locOff > cdOffset {
			return zipIndex{}, errors.New("ipa: invalid ZIP local entry offset")
		}
		entries = append(entries, zipCdEntry{
			name:        name,
			localOffset: int64(locOff),
			raw:         cdBuf[pos : pos+totalLen],
		})
		pos += totalLen
	}
	if uint64(len(entries)) != entriesTotal {
		return zipIndex{}, errors.New("ipa: ZIP Central Directory count mismatch")
	}
	return zipIndex{
		entries:  entries,
		cdOffset: int64(cdOffset),
		cdSize:   int64(cdSize),
		modTime:  modTime,
	}, nil
}

func resolveZip64Offset(extra []byte, needUncomp, needComp bool) (uint64, bool) {
	for pos := 0; pos+4 <= len(extra); {
		tag := binary.LittleEndian.Uint16(extra[pos : pos+2])
		fieldLen := int(binary.LittleEndian.Uint16(extra[pos+2 : pos+4]))
		pos += 4
		if pos+fieldLen > len(extra) {
			return 0, false
		}
		if tag == zip64ExtraTag {
			off := 0
			if needUncomp {
				off += 8
			}
			if needComp {
				off += 8
			}
			if off+8 > fieldLen {
				return 0, false
			}
			return binary.LittleEndian.Uint64(extra[pos+off : pos+off+8]), true
		}
		pos += fieldLen
	}
	return 0, false
}

func computeTailSplit(idx zipIndex, removeSet map[string]bool) (prefixEnd int64, kept []zipCdEntry, err error) {
	byOffset := slices.Clone(idx.entries)
	slices.SortFunc(byOffset, func(a, b zipCdEntry) int {
		if a.localOffset != b.localOffset {
			return cmp.Compare(a.localOffset, b.localOffset)
		}
		return cmp.Compare(a.name, b.name)
	})

	firstRemoved := -1
	for i, entry := range byOffset {
		if removeSet[entry.name] {
			firstRemoved = i
			break
		}
	}
	prefixEnd = idx.cdOffset
	if firstRemoved >= 0 {
		for _, after := range byOffset[firstRemoved:] {
			if !removeSet[after.name] {
				return 0, nil, ErrOverlayNotTailContiguous
			}
		}
		prefixEnd = byOffset[firstRemoved].localOffset
	}
	kept = make([]zipCdEntry, 0, len(idx.entries))
	for _, entry := range idx.entries {
		if !removeSet[entry.name] {
			kept = append(kept, entry)
		}
	}
	return prefixEnd, kept, nil
}

func buildZipTail(prefixEnd int64, kept []zipCdEntry, addEntries []OverlayEntry, modTime time.Time) ([]byte, error) {
	// Preserve caller entry order so AppleseumManifest.json remains the final entry when appended last.
	dosTime, dosDate := zipnorm.ToMsDosTime(modTime)

	var out []byte
	var addedCd []byte
	for _, entry := range addEntries {
		if len(entry.Name) > math.MaxUint16 {
			clear(out)
			return nil, errors.New("ipa: overlay entry name too long")
		}
		if uint64(len(entry.Body)) > math.MaxUint32 {
			clear(out)
			return nil, errors.New("ipa: overlay entry body too large")
		}
		localOffset := prefixEnd + int64(len(out))
		crc := crc32.ChecksumIEEE(entry.Body)
		var flags uint16
		if !zipnorm.IsAsciiName(entry.Name) {
			flags = zipFlagUtf8
		}
		size32 := uint32(len(entry.Body))

		// Local File Header (uncompressed Stored entry without data descriptor).
		out = binary.LittleEndian.AppendUint32(out, zipLocalFileHeaderSig)
		out = binary.LittleEndian.AppendUint16(out, zipVersionDef)
		out = binary.LittleEndian.AppendUint16(out, flags)
		out = binary.LittleEndian.AppendUint16(out, zip.Store)
		out = binary.LittleEndian.AppendUint16(out, dosTime)
		out = binary.LittleEndian.AppendUint16(out, dosDate)
		out = binary.LittleEndian.AppendUint32(out, crc)
		out = binary.LittleEndian.AppendUint32(out, size32)
		out = binary.LittleEndian.AppendUint32(out, size32)
		out = binary.LittleEndian.AppendUint16(out, uint16(len(entry.Name)))
		out = binary.LittleEndian.AppendUint16(out, 0)
		out = append(out, entry.Name...)
		out = append(out, entry.Body...)

		// Central Directory Header.
		needZip64Offset := uint64(localOffset) >= zip64Limit32
		ver := uint16(zipVersionDef)
		var extraLen uint16
		off32 := uint32(localOffset)
		if needZip64Offset {
			ver = zipVersion64
			extraLen = 12
			off32 = zip64Limit32
		}
		addedCd = binary.LittleEndian.AppendUint32(addedCd, zipCentralDirHeaderSig)
		addedCd = binary.LittleEndian.AppendUint16(addedCd, ver)
		addedCd = binary.LittleEndian.AppendUint16(addedCd, ver)
		addedCd = binary.LittleEndian.AppendUint16(addedCd, flags)
		addedCd = binary.LittleEndian.AppendUint16(addedCd, zip.Store)
		addedCd = binary.LittleEndian.AppendUint16(addedCd, dosTime)
		addedCd = binary.LittleEndian.AppendUint16(addedCd, dosDate)
		addedCd = binary.LittleEndian.AppendUint32(addedCd, crc)
		addedCd = binary.LittleEndian.AppendUint32(addedCd, size32)
		addedCd = binary.LittleEndian.AppendUint32(addedCd, size32)
		addedCd = binary.LittleEndian.AppendUint16(addedCd, uint16(len(entry.Name)))
		addedCd = binary.LittleEndian.AppendUint16(addedCd, extraLen)
		addedCd = binary.LittleEndian.AppendUint16(addedCd, 0)
		addedCd = binary.LittleEndian.AppendUint16(addedCd, 0)
		addedCd = binary.LittleEndian.AppendUint16(addedCd, 0)
		addedCd = binary.LittleEndian.AppendUint32(addedCd, zipExternalFileMode)
		addedCd = binary.LittleEndian.AppendUint32(addedCd, off32)
		addedCd = append(addedCd, entry.Name...)
		if needZip64Offset {
			addedCd = binary.LittleEndian.AppendUint16(addedCd, zip64ExtraTag)
			addedCd = binary.LittleEndian.AppendUint16(addedCd, 8)
			addedCd = binary.LittleEndian.AppendUint64(addedCd, uint64(localOffset))
		}
	}

	newCdOffset := uint64(prefixEnd) + uint64(len(out))
	for _, item := range kept {
		out = append(out, item.raw...)
	}
	out = append(out, addedCd...)

	newCdSize := uint64(prefixEnd) + uint64(len(out)) - newCdOffset
	totalEntries := uint64(len(kept) + len(addEntries))
	if totalEntries >= zip64Limit16 || newCdSize >= zip64Limit32 || newCdOffset >= zip64Limit32 {
		z64Off := uint64(prefixEnd) + uint64(len(out))
		out = binary.LittleEndian.AppendUint32(out, zip64EocdSig)
		out = binary.LittleEndian.AppendUint64(out, zip64EocdBytes-12)
		out = binary.LittleEndian.AppendUint16(out, zipVersion64)
		out = binary.LittleEndian.AppendUint16(out, zipVersion64)
		out = binary.LittleEndian.AppendUint32(out, 0)
		out = binary.LittleEndian.AppendUint32(out, 0)
		out = binary.LittleEndian.AppendUint64(out, totalEntries)
		out = binary.LittleEndian.AppendUint64(out, totalEntries)
		out = binary.LittleEndian.AppendUint64(out, newCdSize)
		out = binary.LittleEndian.AppendUint64(out, newCdOffset)

		out = binary.LittleEndian.AppendUint32(out, zip64EocdLocatorSig)
		out = binary.LittleEndian.AppendUint32(out, 0)
		out = binary.LittleEndian.AppendUint64(out, z64Off)
		out = binary.LittleEndian.AppendUint32(out, 1)
	}

	eocdEntries := uint16(min(totalEntries, zip64Limit16))
	eocdSize := uint32(min(newCdSize, zip64Limit32))
	eocdOff := uint32(min(newCdOffset, zip64Limit32))

	out = binary.LittleEndian.AppendUint32(out, zipEocdSig)
	out = binary.LittleEndian.AppendUint16(out, 0)
	out = binary.LittleEndian.AppendUint16(out, 0)
	out = binary.LittleEndian.AppendUint16(out, eocdEntries)
	out = binary.LittleEndian.AppendUint16(out, eocdEntries)
	out = binary.LittleEndian.AppendUint32(out, eocdSize)
	out = binary.LittleEndian.AppendUint32(out, eocdOff)
	out = binary.LittleEndian.AppendUint16(out, 0)
	return out, nil
}
