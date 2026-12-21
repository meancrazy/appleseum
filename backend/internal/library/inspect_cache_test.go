package library

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hyperion-cs/appleseum/applekit/ipa"

	"appleseum/backend/internal/db"
	"appleseum/backend/internal/wire"
)

func openTestLibrary(t *testing.T) (string, *db.Db, *Service) {
	t.Helper()
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "packages"), 0o700); err != nil {
		t.Fatal(err)
	}
	store, err := db.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	return dir, store, New(store, nil, func(string, error) {}, false)
}

func TestInspectCacheHitsMemoryAndRefreshesExpiry(t *testing.T) {
	dir, _, svc := openTestLibrary(t)
	blobSha := strings.Repeat("b", 64)
	blobPath := filepath.Join(dir, "packages", "cached.ipa")
	if err := os.WriteFile(blobPath, []byte("not a zip"), 0o600); err != nil {
		t.Fatal(err)
	}

	seeded := ipa.Details{
		Metadata: ipa.Metadata{
			Bundle:  "com.example.cached",
			Version: "12",
			Name:    "Cached App",
		},
		Platforms: []string{"iPhoneOS"},
		CodeSign: ipa.CodeSignDetails{
			Status:        ipa.CodeSignAppleAppStore,
			CertExpiresAt: time.Now().UTC().Add(-time.Hour).Format(time.RFC3339),
			CertExpired:   false,
		},
		Sinfs: []ipa.SinfDetails{{
			Path: "Payload/App.app/SC_Info/App.sinf",
			Raw:  []byte{1, 2, 3},
		}},
		NeedsZipNormalization: false,
	}

	// Partial verification (verifyFull=false) must never be stored as verified.
	svc.CacheInspection(blobSha, blobPath, seeded, ipa.FairPlayVerifyVerified, false)
	partial, err := svc.InspectBlob(blobSha, blobPath)
	if err != nil {
		t.Fatalf("InspectBlob partial hit: %v", err)
	}
	if partial.VerifyFull || partial.Verify != ipa.FairPlayVerifyNone {
		t.Fatalf("expected partial verification suppressed, got verify=%q full=%v", partial.Verify, partial.VerifyFull)
	}

	// Full verification stays cached in memory and refreshes expiry flags.
	svc.CacheInspection(blobSha, blobPath, seeded, ipa.FairPlayVerifyVerified, true)

	got, err := svc.InspectBlob(blobSha, blobPath)
	if err != nil {
		t.Fatalf("InspectBlob memory hit: %v", err)
	}
	if !got.VerifyFull || got.Verify != ipa.FairPlayVerifyVerified || got.Details.Metadata.Bundle != "com.example.cached" || !got.Details.CodeSign.CertExpired {
		t.Fatalf("unexpected memory-cached details: %+v", got)
	}

	// Mutating returned slices must not corrupt the cached entry.
	got.Details.Platforms[0] = "mutated"
	got.Details.Sinfs[0].Raw[0] = 99
	gotAgain, err := svc.InspectBlob(blobSha, blobPath)
	if err != nil {
		t.Fatalf("InspectBlob after caller mutation: %v", err)
	}
	if gotAgain.Details.Platforms[0] != "iPhoneOS" || gotAgain.Details.Sinfs[0].Raw[0] != 1 {
		t.Fatalf("caller mutation leaked into cache: %+v", gotAgain.Details)
	}

	// Partial update with matching file metadata must not downgrade a verified entry.
	svc.CacheInspection(blobSha, blobPath, seeded, ipa.FairPlayVerifyNone, false)
	afterPartial, err := svc.InspectBlob(blobSha, blobPath)
	if err != nil || !afterPartial.VerifyFull || afterPartial.Verify != ipa.FairPlayVerifyVerified {
		t.Fatalf("expected memory cache to preserve verified status, got err=%v bi=%+v", err, afterPartial)
	}

	// BlobNeedsNormalization must hit cache without opening the ZIP.
	needsNorm, err := svc.BlobNeedsNormalization(blobSha, blobPath)
	if err != nil || needsNorm {
		t.Fatalf("BlobNeedsNormalization = (%v, %v), want (false, nil)", needsNorm, err)
	}

	// Rewriting the file in place (changing size and/or mtime) must miss the cache.
	if err := os.WriteFile(blobPath, []byte("still not a zip, changed"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.InspectBlob(blobSha, blobPath); err == nil {
		t.Fatal("expected cache miss error after in-place file modification")
	}

	// Changing only mtime must also miss the cache.
	future := time.Now().Add(time.Minute)
	if err := os.Chtimes(blobPath, future, future); err != nil {
		t.Fatal(err)
	}
	svc.CacheInspection(blobSha, blobPath, seeded, ipa.FairPlayVerifyVerified, true)
	past := time.Now().Add(-time.Minute)
	if err := os.Chtimes(blobPath, past, past); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.InspectBlob(blobSha, blobPath); err == nil {
		t.Fatal("expected cache miss error after mtime change")
	}

	// Direct eviction drops entry from memory.
	svc.CacheInspection(blobSha, blobPath, seeded, ipa.FairPlayVerifyVerified, true)
	svc.evictInspectCache(blobSha)
	if _, ok := svc.inspectCache.get(blobSha); ok {
		t.Fatal("expected evicted entry removed from memory cache")
	}
}

func TestInspectCacheLruEvictsOldestEntries(t *testing.T) {
	var cache inspectCacheStore
	for i := range inspectCacheMaxEntries + 10 {
		key := fmt.Sprintf("%064x", i)
		cache.set(key, cachedInspection{fileSize: int64(i)})
	}
	if got := cache.len(); got != inspectCacheMaxEntries {
		t.Fatalf("cache.len() = %d, want %d", got, inspectCacheMaxEntries)
	}
	oldest := fmt.Sprintf("%064x", 0)
	if _, ok := cache.get(oldest); ok {
		t.Fatal("expected oldest entry to be evicted")
	}
	newest := fmt.Sprintf("%064x", inspectCacheMaxEntries+9)
	if _, ok := cache.get(newest); !ok {
		t.Fatal("expected newest entry to remain cached")
	}
}

func TestApplyRepackToDetailsMovesExistingManifestToTail(t *testing.T) {
	d := ipa.Details{
		PortableManifest:       ipa.PortableValid,
		PortableManifestAtTail: false,
		NeedsZipNormalization:  true,
	}
	updated := applyRepackToDetails(d, ipa.RepackOptions{NormalizeZip: true})
	if !updated.PortableManifestAtTail || updated.NeedsZipNormalization {
		t.Fatalf("unexpected details after NormalizeZip repack: %+v", updated)
	}
}

func TestServiceDeleteEvictsInspectCache(t *testing.T) {
	ctx := context.Background()
	_, store, svc := openTestLibrary(t)

	pkgId := db.NewId()
	blobSha := strings.Repeat("c", 64)
	blobPath := store.BlobPath(blobSha)
	tmpPath := filepath.Join(filepath.Dir(blobPath), "upload.tmp")
	if err := os.WriteFile(tmpPath, []byte("ipa"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := store.EnsureLocalSession(ctx, "csrf"); err != nil {
		t.Fatal(err)
	}
	if err := store.BeginImport(ctx, db.Import{Id: pkgId, Owner: "", SessionId: "local", Name: "Demo", AppId: -1, Total: 3}); err != nil {
		t.Fatal(err)
	}
	if err := store.PublishImport(ctx, pkgId, "", -1, tmpPath, ipa.Metadata{Bundle: "com.example.del", Version: "1", Name: "Demo"}, 3, "", blobSha); err != nil {
		t.Fatal(err)
	}
	svc.CacheInspection(blobSha, blobPath, ipa.Details{Metadata: ipa.Metadata{Bundle: "com.example.del"}}, ipa.FairPlayVerifyNone, false)
	if _, ok := svc.inspectCache.get(blobSha); !ok {
		t.Fatal("expected cached entry before delete")
	}
	if err := svc.Delete(ctx, db.Scope{}, db.Scope{}, wire.Selection{Ids: []string{pkgId}}, false); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, ok := svc.inspectCache.get(blobSha); ok {
		t.Fatal("expected cached entry evicted from memory on Delete")
	}
}
