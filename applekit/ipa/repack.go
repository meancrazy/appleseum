package ipa

import (
	"archive/zip"
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"hash"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/hyperion-cs/appleseum/applekit/internal/bundle"
	"github.com/hyperion-cs/appleseum/applekit/internal/fairplay"
	"github.com/hyperion-cs/appleseum/applekit/internal/plistutil"
	"github.com/hyperion-cs/appleseum/applekit/internal/zipnorm"
	"howett.net/plist"
)

const (
	repackWriteBuffer = 524_288
	repackCopyBuffer  = 65_536
)

// RepackResult summarizes the outcome of RepackIpaWithHash.
type RepackResult struct {
	Changed bool
	Sha256  string
	Size    int64
}

// TargetKey holds decrypted target FairPlay credentials for synthesizing SINF entries.
type TargetKey struct {
	Dsid     uint64
	User     uint32
	KeyId    uint32
	Label    string
	ModelKey [16]byte
}

// Clear wipes sensitive target model key material from memory.
func (k *TargetKey) Clear() {
	if k != nil {
		clear(k.ModelKey[:])
		*k = TargetKey{}
	}
}

// ReadAndSynthesizePortableSinfs reads any AppleseumManifest.json in ipaPath, resolves target
// once via resolveTarget, and synthesizes bound .sinf blobs in a single ZIP parse.
// Returns (nil, false, nil) when no portable manifest exists (or when ipaPath is not a ZIP archive).
func ReadAndSynthesizePortableSinfs(ipaPath string, target *TargetKey, resolved *bool, resolveTarget func() (TargetKey, error)) (map[string][]byte, bool, error) {
	if target == nil || resolved == nil {
		return nil, false, ErrInvalidPortableManifest
	}
	manifest, readErr := ReadPortableManifest(ipaPath)
	if readErr != nil {
		if errors.Is(readErr, os.ErrNotExist) || errors.Is(readErr, zip.ErrFormat) {
			return nil, false, nil
		}
		return nil, false, readErr
	}
	defer manifest.Clear()
	if !*resolved {
		if resolveTarget == nil {
			return nil, false, errors.New("ipa: missing target resolver")
		}
		next, err := resolveTarget()
		if err != nil {
			return nil, false, err
		}
		*target = next
		*resolved = true
	}
	sinfs, err := SynthesizeSinfsFromManifest(manifest, target.Dsid, target.User, target.KeyId, target.ModelKey)
	if err != nil {
		return nil, false, err
	}
	return sinfs, true, nil
}

// RepackOptions controls how RepackIpa transforms an IPA archive.
type RepackOptions struct {
	RemoveSinfs      bool
	CleanMetadata    bool
	PortableManifest []byte
	RemovePortable   bool
	AllowInPlace     bool
	NormalizeZip     bool
}

// NeedsZipNormalization reports whether ipaPath contains non-normalized ZIP entry headers
// that require full archive normalization via repackAtomic.
func NeedsZipNormalization(ipaPath string) (bool, error) {
	zr, err := zip.OpenReader(ipaPath)
	if err != nil {
		return false, err
	}
	defer zr.Close()
	return zipnorm.NeedsNormalization(&zr.Reader), nil
}

// CleanItunesMetadata strips account-identifying keys from iTunesMetadata.plist
// and reports whether any keys were removed.
func CleanItunesMetadata(raw []byte) (cleaned []byte, changed bool, err error) {
	var fields map[string]any
	if _, err := plistutil.Unmarshal(raw, &fields); err != nil {
		return nil, false, err
	}
	for _, key := range bundle.AccountMetadataKeys {
		if _, exists := fields[key]; exists {
			delete(fields, key)
			changed = true
		}
	}
	if !changed {
		return nil, false, nil
	}
	out, err := plist.Marshal(fields, plist.XMLFormat)
	if err != nil {
		return nil, false, err
	}
	return out, true, nil
}

// SynthesizeSinfsFromManifest generates donorless synthetic SINF blobs for targetAccount
// from an already-parsed PortableManifest without reopening the archive on disk.
func SynthesizeSinfsFromManifest(manifest PortableManifest, targetDsid uint64, targetUser, targetKeyId uint32, targetModelKey [16]byte) (map[string][]byte, error) {
	out := make(map[string][]byte, len(manifest.Sinfs))
	for _, item := range manifest.Sinfs {
		var recipe fairplay.SinfRecipe
		copy(recipe.InnerKey[:], item.InnerKey)
		copy(recipe.InnerIviv[:], item.InnerIviv)
		recipe.Righ = item.Righ
		sinfRaw, err := fairplay.SynthesizeSinf(recipe, targetDsid, targetUser, targetKeyId, targetModelKey, "")
		recipe.Clear()
		if err != nil {
			return nil, err
		}
		out[item.SinfPath] = sinfRaw
	}
	return out, nil
}

// SynthesizePortableSinfs reads AppleseumManifest.json from ipaPath and generates
// donorless synthetic SINF blobs for the target account.
func SynthesizePortableSinfs(ipaPath string, targetDsid uint64, targetUser, targetKeyId uint32, targetModelKey [16]byte) (map[string][]byte, error) {
	manifest, err := ReadPortableManifest(ipaPath)
	if err != nil {
		return nil, err
	}
	defer manifest.Clear()

	return SynthesizeSinfsFromManifest(manifest, targetDsid, targetUser, targetKeyId, targetModelKey)
}

// RepackIpa updates srcPath according to opts and writes the result to dstPath.
// When AllowInPlace is true on srcPath == dstPath and modified entries lie at the tail,
// it updates the ZIP tail in place without copying earlier payload entries.
func RepackIpa(ctx context.Context, srcPath, dstPath string, opts RepackOptions) (bool, error) {
	res, err := repackIpa(ctx, srcPath, dstPath, opts, false)
	return res.Changed, err
}

// RepackIpaWithHash behaves like RepackIpa and, when a full atomic rewrite occurs,
// also returns the SHA-256 hex digest and byte size computed on the fly while writing.
// When no full rewrite occurs (unchanged or tail-in-place), Sha256 is empty.
func RepackIpaWithHash(ctx context.Context, srcPath, dstPath string, opts RepackOptions) (RepackResult, error) {
	return repackIpa(ctx, srcPath, dstPath, opts, true)
}

func repackIpa(ctx context.Context, srcPath, dstPath string, opts RepackOptions, computeHash bool) (RepackResult, error) {
	if err := ctx.Err(); err != nil {
		return RepackResult{}, err
	}
	if len(opts.PortableManifest) > 0 {
		if _, ok := ValidatePortableManifest(opts.PortableManifest); !ok {
			return RepackResult{}, errors.New("ipa: invalid AppleseumManifest.json")
		}
	}

	removeSet, addEntries, ownedSecret, modTime, changed, needsNorm, err := planRepack(srcPath, opts)
	if ownedSecret != nil {
		defer clear(ownedSecret)
	}
	if err != nil {
		return RepackResult{}, err
	}
	if !changed {
		if srcPath == dstPath {
			return RepackResult{}, nil
		}
		shaHex, size, err := copyArchiveFile(ctx, srcPath, dstPath, computeHash)
		if err != nil {
			return RepackResult{}, err
		}
		return RepackResult{Changed: false, Sha256: shaHex, Size: size}, nil
	}

	if srcPath == dstPath && opts.AllowInPlace && !(opts.NormalizeZip && needsNorm) {
		if err := repackTailInPlace(dstPath, removeSet, addEntries, modTime); err == nil {
			return RepackResult{Changed: true}, nil
		} else if !errors.Is(err, ErrOverlayNotTailContiguous) {
			return RepackResult{}, err
		}
	}

	shaHex, size, err := repackAtomic(ctx, srcPath, dstPath, removeSet, addEntries, modTime, computeHash)
	if err != nil {
		return RepackResult{}, err
	}
	return RepackResult{Changed: true, Sha256: shaHex, Size: size}, nil
}

func planRepack(srcPath string, opts RepackOptions) (removeSet map[string]bool, addEntries []OverlayEntry, ownedSecret []byte, modTime time.Time, changed, needsNorm bool, err error) {
	info, err := os.Stat(srcPath)
	if err != nil {
		return nil, nil, nil, time.Time{}, false, false, err
	}
	modTime = info.ModTime()

	zr, err := zip.OpenReader(srcPath)
	if err != nil {
		return nil, nil, nil, time.Time{}, false, false, err
	}
	defer zr.Close()
	needsNorm = zipnorm.NeedsNormalization(&zr.Reader)
	if opts.NormalizeZip && needsNorm {
		changed = true
	}

	removeSet = make(map[string]bool)
	var metaFile, portableFile *zip.File

	for _, f := range zr.File {
		switch {
		case opts.RemoveSinfs && isSinfEntry(f):
			removeSet[f.Name] = true
			changed = true
		case f.Name == "iTunesMetadata.plist":
			metaFile = f
		case f.Name == PortableManifestFilename:
			portableFile = f
		}
	}
	portableIsLast := false
	if portableFile != nil {
		if atTail, tailErr := isTailZipEntry(srcPath, PortableManifestFilename); tailErr == nil {
			portableIsLast = atTail
		}
	}

	if opts.CleanMetadata && metaFile != nil {
		rawMeta, err := readZipBytes(metaFile, maxItunesMetadataBytes)
		if err != nil {
			return nil, nil, nil, time.Time{}, false, false, err
		}
		cleaned, metaChanged, err := CleanItunesMetadata(rawMeta)
		if err != nil {
			return nil, nil, nil, time.Time{}, false, false, err
		}
		if metaChanged {
			removeSet["iTunesMetadata.plist"] = true
			addEntries = append(addEntries, OverlayEntry{Name: "iTunesMetadata.plist", Body: cleaned})
			changed = true
		}
	}

	if opts.RemovePortable && portableFile != nil {
		removeSet[PortableManifestFilename] = true
		changed = true
	} else if len(opts.PortableManifest) > 0 {
		needWrite := portableFile == nil || !portableIsLast || len(addEntries) > 0
		if !needWrite {
			existing, readErr := readZipBytes(portableFile, maxPortableManifestBytes)
			if readErr != nil || !bytes.Equal(existing, opts.PortableManifest) {
				needWrite = true
			}
			clear(existing)
		}
		if needWrite {
			if portableFile != nil {
				removeSet[PortableManifestFilename] = true
			}
			// Keep AppleseumManifest.json as the final entry before the Central Directory.
			addEntries = append(addEntries, OverlayEntry{Name: PortableManifestFilename, Body: opts.PortableManifest})
			changed = true
		}
	} else if portableFile != nil && (!portableIsLast || len(addEntries) > 0) {
		// Re-append an existing portable manifest as the final entry so zero-copy overlays stay valid.
		existing, readErr := readZipBytes(portableFile, maxPortableManifestBytes)
		if readErr != nil {
			clear(existing)
			return nil, nil, nil, time.Time{}, false, false, readErr
		}
		ownedSecret = existing
		removeSet[PortableManifestFilename] = true
		addEntries = append(addEntries, OverlayEntry{Name: PortableManifestFilename, Body: existing})
		changed = true
	}

	return removeSet, addEntries, ownedSecret, modTime, changed, needsNorm, nil
}

func repackTailInPlace(path string, removeSet map[string]bool, addEntries []OverlayEntry, modTime time.Time) error {
	file, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	defer file.Close()

	stat, err := file.Stat()
	if err != nil {
		return err
	}
	idx, err := readZipIndex(file, stat.Size(), modTime)
	if err != nil {
		return err
	}
	prefixEnd, kept, err := computeTailSplit(idx, removeSet)
	if err != nil {
		return err
	}
	tail, err := buildZipTail(prefixEnd, kept, addEntries, modTime)
	if err != nil {
		return err
	}
	defer clear(tail)

	if _, err := file.WriteAt(tail, prefixEnd); err != nil {
		return err
	}
	if err := file.Truncate(prefixEnd + int64(len(tail))); err != nil {
		return err
	}
	return file.Sync()
}

func repackAtomic(ctx context.Context, srcPath, dstPath string, removeSet map[string]bool, addEntries []OverlayEntry, modTime time.Time, computeHash bool) (shaHex string, totalSize int64, err error) {
	zr, err := zip.OpenReader(srcPath)
	if err != nil {
		return "", 0, err
	}
	defer zr.Close()

	tmpFile, err := os.CreateTemp(filepath.Dir(dstPath), ".repack-*")
	if err != nil {
		return "", 0, err
	}
	tmpName := tmpFile.Name()
	defer func() {
		if closeErr := tmpFile.Close(); closeErr != nil && !errors.Is(closeErr, os.ErrClosed) {
			err = errors.Join(err, closeErr)
		}
		if err != nil {
			_ = os.Remove(tmpName)
		}
	}()

	bw := bufio.NewWriterSize(tmpFile, repackWriteBuffer)
	var outWriter io.Writer = bw
	var hasher hash.Hash
	var cw *countingWriter
	if computeHash {
		hasher = sha256.New()
		cw = &countingWriter{writer: io.MultiWriter(bw, hasher)}
		outWriter = cw
	}
	zw := zip.NewWriter(outWriter)
	copyBuf := make([]byte, repackCopyBuffer)
	if err := zipnorm.CopyRawEntries(ctx, &zr.Reader, zw, removeSet, copyBuf); err != nil {
		return "", 0, err
	}
	for _, entry := range addEntries {
		if err := ctx.Err(); err != nil {
			return "", 0, err
		}
		method := uint16(zip.Deflate)
		if entry.Name == PortableManifestFilename {
			method = zip.Store
		}
		if err := zipnorm.WriteFile(zw, entry.Name, entry.Body, method, modTime); err != nil {
			return "", 0, err
		}
	}
	if err := zw.Close(); err != nil {
		return "", 0, err
	}
	if err := bw.Flush(); err != nil {
		return "", 0, err
	}
	if err := tmpFile.Sync(); err != nil {
		return "", 0, err
	}
	if err := tmpFile.Close(); err != nil {
		return "", 0, err
	}
	if err := zr.Close(); err != nil {
		return "", 0, err
	}
	if err := ctx.Err(); err != nil {
		return "", 0, err
	}
	if err := os.Rename(tmpName, dstPath); err != nil {
		return "", 0, err
	}
	if computeHash {
		return hex.EncodeToString(hasher.Sum(nil)), cw.n, nil
	}
	return "", 0, nil
}

type countingWriter struct {
	writer io.Writer
	n      int64
}

func (w *countingWriter) Write(p []byte) (int, error) {
	n, err := w.writer.Write(p)
	w.n += int64(n)
	return n, err
}

func copyArchiveFile(ctx context.Context, srcPath, dstPath string, computeHash bool) (shaHex string, totalSize int64, err error) {
	src, err := os.Open(srcPath)
	if err != nil {
		return "", 0, err
	}
	defer src.Close()

	tmpFile, err := os.CreateTemp(filepath.Dir(dstPath), ".repack-copy-*")
	if err != nil {
		return "", 0, err
	}
	tmpName := tmpFile.Name()
	defer func() {
		if closeErr := tmpFile.Close(); closeErr != nil && !errors.Is(closeErr, os.ErrClosed) {
			err = errors.Join(err, closeErr)
		}
		if err != nil {
			_ = os.Remove(tmpName)
		}
	}()

	var hasher hash.Hash
	if computeHash {
		hasher = sha256.New()
	}
	buf := make([]byte, repackWriteBuffer)
	for {
		if err := ctx.Err(); err != nil {
			return "", 0, err
		}
		n, readErr := src.Read(buf)
		if n > 0 {
			if _, writeErr := tmpFile.Write(buf[:n]); writeErr != nil {
				return "", 0, writeErr
			}
			if hasher != nil {
				_, _ = hasher.Write(buf[:n])
				totalSize += int64(n)
			}
		}
		if errors.Is(readErr, io.EOF) {
			break
		}
		if readErr != nil {
			return "", 0, readErr
		}
	}
	if err := tmpFile.Sync(); err != nil {
		return "", 0, err
	}
	if err := tmpFile.Close(); err != nil {
		return "", 0, err
	}
	if err := os.Rename(tmpName, dstPath); err != nil {
		return "", 0, err
	}
	if hasher != nil {
		return hex.EncodeToString(hasher.Sum(nil)), totalSize, nil
	}
	return "", 0, nil
}
