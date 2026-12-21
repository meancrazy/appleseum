package library

import (
	"container/list"
	"os"
	"sync"
	"time"

	"github.com/hyperion-cs/appleseum/applekit/ipa"

	"appleseum/backend/internal/db"
)

const (
	inspectCacheMaxEntries = 128
)

// BlobInspection is the cached inspection result for one IPA blob on disk.
type BlobInspection struct {
	Details    ipa.Details
	Verify     ipa.FairPlayVerifyStatus
	VerifyFull bool
}

type cachedInspection struct {
	details    ipa.Details
	verify     ipa.FairPlayVerifyStatus
	verifyFull bool
	fileSize   int64
	mtimeNs    int64
}

type inspectCacheEntry struct {
	key   string
	value cachedInspection
}

type inspectCacheStore struct {
	mu      sync.Mutex
	order   *list.List
	entries map[string]*list.Element
}

func (c *inspectCacheStore) initLocked() {
	if c.order == nil {
		c.order = list.New()
		c.entries = make(map[string]*list.Element)
	}
}

func (c *inspectCacheStore) get(sha256 string) (cachedInspection, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if elem, ok := c.entries[sha256]; ok {
		c.order.MoveToFront(elem)
		entry := elem.Value.(*inspectCacheEntry).value
		entry.details = entry.details.Clone()
		return entry, true
	}
	return cachedInspection{}, false
}

func (c *inspectCacheStore) set(sha256 string, entry cachedInspection) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.initLocked()
	entry.details = entry.details.Clone()
	if elem, ok := c.entries[sha256]; ok {
		prev := elem.Value.(*inspectCacheEntry).value
		if !entry.verifyFull && prev.verifyFull && prev.fileSize == entry.fileSize && prev.mtimeNs == entry.mtimeNs {
			entry.verify = prev.verify
			entry.verifyFull = true
		}
		elem.Value.(*inspectCacheEntry).value = entry
		c.order.MoveToFront(elem)
		return
	}
	elem := c.order.PushFront(&inspectCacheEntry{key: sha256, value: entry})
	c.entries[sha256] = elem
	for c.order.Len() > inspectCacheMaxEntries {
		back := c.order.Back()
		if back == nil {
			break
		}
		c.order.Remove(back)
		delete(c.entries, back.Value.(*inspectCacheEntry).key)
	}
}

func (c *inspectCacheStore) delete(sha256 string) {
	c.mu.Lock()
	if elem, ok := c.entries[sha256]; ok {
		c.order.Remove(elem)
		delete(c.entries, sha256)
	}
	c.mu.Unlock()
}

func (c *inspectCacheStore) len() int {
	c.mu.Lock()
	n := len(c.entries)
	c.mu.Unlock()
	return n
}

func statRegularFile(path string) (size, mtimeNs int64, ok bool) {
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		return 0, 0, false
	}
	return info.Size(), info.ModTime().UnixNano(), true
}

// InspectBlob returns cached inspection metadata for blobSha256 when present in RAM and matching
// path's current size and mtime, recomputing time-dependent expiry flags against now.
// On a cache miss it runs ipa.InspectDetails(path), caches a deep clone without probe buffers,
// and returns the live inspected Details so callers can reuse its mainProbe.
func (s *Service) InspectBlob(blobSha256, path string) (BlobInspection, error) {
	if cached, ok := s.loadCachedInspection(blobSha256, path); ok {
		cached.details.RefreshExpiry(time.Now())
		return BlobInspection{
			Details:    cached.details,
			Verify:     cached.verify,
			VerifyFull: cached.verifyFull,
		}, nil
	}
	inspected, err := ipa.InspectDetails(path)
	if err != nil {
		return BlobInspection{}, err
	}
	s.CacheInspection(blobSha256, path, inspected, ipa.FairPlayVerifyNone, false)
	return BlobInspection{
		Details:    inspected,
		Verify:     ipa.FairPlayVerifyNone,
		VerifyFull: false,
	}, nil
}

// CacheInspection stores inspected details in the in-memory LRU cache, tagged with path's
// current size and mtime so in-place rewrites invalidate the entry automatically.
// Portable FairPlay verification status is stored only when verifyFull is true and never
// downgrades an already-verified entry for the same file metadata.
func (s *Service) CacheInspection(blobSha256, path string, d ipa.Details, verify ipa.FairPlayVerifyStatus, verifyFull bool) {
	if !db.ValidBlobSha256(blobSha256) {
		return
	}
	fileSize, mtimeNs, ok := statRegularFile(path)
	if !ok {
		return
	}
	if !verifyFull {
		verify = ipa.FairPlayVerifyNone
	}
	s.inspectCache.set(blobSha256, cachedInspection{
		details:    d,
		verify:     verify,
		verifyFull: verifyFull,
		fileSize:   fileSize,
		mtimeNs:    mtimeNs,
	})
}

func (s *Service) evictInspectCache(blobSha256s ...string) {
	for _, sha := range blobSha256s {
		if db.ValidBlobSha256(sha) {
			s.inspectCache.delete(sha)
		}
	}
}

// BlobNeedsNormalization reports whether the archive requires ZIP header normalization,
// consulting the in-memory inspection cache before opening the ZIP on disk.
func (s *Service) BlobNeedsNormalization(blobSha256, path string) (bool, error) {
	if cached, ok := s.loadCachedInspection(blobSha256, path); ok {
		return cached.details.NeedsZipNormalization, nil
	}
	return ipa.NeedsZipNormalization(path)
}

func (s *Service) loadCachedInspection(blobSha256, path string) (cachedInspection, bool) {
	if !db.ValidBlobSha256(blobSha256) {
		return cachedInspection{}, false
	}
	fileSize, mtimeNs, ok := statRegularFile(path)
	if !ok {
		return cachedInspection{}, false
	}
	entry, ok := s.inspectCache.get(blobSha256)
	if !ok || entry.fileSize != fileSize || entry.mtimeNs != mtimeNs {
		return cachedInspection{}, false
	}
	return entry, true
}

func applyRepackToDetails(d ipa.Details, opts ipa.RepackOptions) ipa.Details {
	if opts.CleanMetadata && d.MetadataPrivacy == ipa.MetadataAccount {
		d.MetadataPrivacy = ipa.MetadataCatalog
	}
	if opts.RemoveSinfs {
		d.Sinfs = nil
	}
	if opts.RemovePortable {
		d.PortableManifest = ipa.PortableAbsent
		d.PortableManifestAtTail = false
		d.PortableRecipeCount = 0
	} else if len(opts.PortableManifest) > 0 {
		d.PortableManifest = ipa.PortableValid
		d.PortableManifestAtTail = true
		if count, ok := ipa.ValidatePortableManifest(opts.PortableManifest); ok {
			d.PortableRecipeCount = count
		}
	} else if d.PortableManifest == ipa.PortableValid {
		// planRepack always re-appends an existing portable manifest as the tail entry on rewrite.
		d.PortableManifestAtTail = true
	}
	if opts.NormalizeZip {
		d.NeedsZipNormalization = false
	}
	switch {
	case d.MetadataPrivacy == ipa.MetadataAccount:
		d.Privacy = ipa.FilePrivacyAccountData
	case len(d.Sinfs) > 0:
		d.Privacy = ipa.FilePrivacySinfTraces
	default:
		d.Privacy = ipa.FilePrivacyClean
		d.AccountHint = ""
	}
	return d
}
