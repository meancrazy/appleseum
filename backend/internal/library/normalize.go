package library

import (
	"context"
	"os"
	"path/filepath"

	"github.com/hyperion-cs/appleseum/applekit/ipa"

	"appleseum/backend/internal/db"
	"appleseum/backend/internal/fault"
	"appleseum/backend/internal/wire"
)

// EnsureNormalized normalizes ZIP headers on disk for any ready packages in input
// created with legacy non-normalized headers, updating their recorded DB sizes.
func (s *Service) EnsureNormalized(ctx context.Context, scope db.Scope, input wire.Selection) error {
	entries, err := s.db.SelectReadyEntries(ctx, scope, input)
	if err != nil {
		return err
	}
	var ids []string
	for _, entry := range entries {
		if entry.Status == wire.Done {
			ids = append(ids, entry.Id)
		}
	}
	return s.ensureNormalizedIds(ctx, ids)
}

func (s *Service) ensureNormalizedIds(ctx context.Context, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	refs, err := s.db.PackageBlobs(ctx, ids)
	if err != nil {
		return err
	}
	if len(refs) == 0 {
		return nil
	}

	var dirty []db.PackageBlobRef
	seen := make(map[string]bool, len(refs))
	s.files.RLock()
	for _, ref := range refs {
		path := s.db.PackageFilePath(ref.Id, ref.BlobSha256)
		if seen[path] {
			continue
		}
		seen[path] = true
		needs, err := s.BlobNeedsNormalization(ref.BlobSha256, path)
		if err == nil && needs {
			dirty = append(dirty, ref)
		}
	}
	s.files.RUnlock()
	if len(dirty) == 0 {
		return nil
	}

	if !s.files.TryLock() {
		return fault.FilesInUse
	}
	defer s.files.Unlock()

	for _, ref := range dirty {
		if err := ctx.Err(); err != nil {
			return err
		}
		path := s.db.PackageFilePath(ref.Id, ref.BlobSha256)
		needs, err := s.BlobNeedsNormalization(ref.BlobSha256, path)
		if err != nil || !needs {
			continue
		}
		if err := s.normalizeOneBlob(ctx, ref, path); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) normalizeOneBlob(ctx context.Context, ref db.PackageBlobRef, path string) error {
	tmpFile, err := os.CreateTemp(filepath.Dir(path), "norm-*.tmp")
	if err != nil {
		s.StorageFailure(err)
		return err
	}
	tmpPath := tmpFile.Name()
	_ = tmpFile.Close()
	defer func() {
		if tmpPath != "" {
			_ = os.Remove(tmpPath)
		}
	}()

	repacked, err := ipa.RepackIpaWithHash(ctx, path, tmpPath, ipa.RepackOptions{NormalizeZip: true})
	if err != nil {
		if ctx.Err() == nil {
			s.StorageFailure(err)
		}
		return err
	}
	if !repacked.Changed && ref.BlobSha256 != "" {
		return nil
	}
	newSha256, newSize := repacked.Sha256, repacked.Size
	if newSha256 == "" {
		newSha256, newSize, err = HashFile(tmpPath)
		if err != nil {
			s.StorageFailure(err)
			return err
		}
	}
	if err := s.db.ReplaceNormalizedBlob(ctx, ref.BlobSha256, ref.Id, tmpPath, newSha256, newSize); err != nil {
		s.StorageFailure(err)
		return err
	}
	s.evictInspectCache(ref.BlobSha256)
	tmpPath = ""
	return nil
}
