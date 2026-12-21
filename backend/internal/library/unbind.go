package library

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strconv"

	"github.com/hyperion-cs/appleseum/applekit"
	"github.com/hyperion-cs/appleseum/applekit/ipa"

	"appleseum/backend/internal/db"
	"appleseum/backend/internal/fault"
	"appleseum/backend/internal/wire"
)

// Unbind strips bound .sinf licenses from id, cleans iTunesMetadata.plist,
// and writes a verified AppleseumManifest.json at the ZIP tail.
// When an IPA has no .sinf but still contains account data in iTunesMetadata.plist,
// Unbind cleans iTunesMetadata.plist without requiring a DRM key.
// Any active hosting session referencing id preserves its original .sinf blobs in hosting_package_sinfs.
func (s *Service) Unbind(ctx context.Context, scope db.Scope, mine bool, id string, auth DetailsAuth) (wire.PackageDetails, error) {
	if auth.Clear != nil {
		defer auth.Clear()
	}
	row, err := s.db.PackageDetailRecord(ctx, scope, id)
	if err != nil {
		return wire.PackageDetails{}, err
	}
	if row.Status != wire.Done {
		return wire.PackageDetails{}, fault.ActionUnavailable
	}
	if !row.CanManage {
		return wire.PackageDetails{}, fault.ReadOnly
	}
	if !s.files.TryLock() {
		return wire.PackageDetails{}, fault.FilesInUse
	}
	defer s.files.Unlock()

	path := s.db.PackageFilePath(row.Id, row.BlobSha256)
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		return wire.PackageDetails{}, fault.MissingPackage
	}
	bi, err := s.InspectBlob(row.BlobSha256, path)
	if err != nil {
		return wire.PackageDetails{}, fault.InvalidIpa
	}
	inspected := bi.Details
	if len(inspected.Sinfs) == 0 && inspected.MetadataPrivacy == ipa.MetadataAccount {
		updated, err := s.repackCow(ctx, row, path, ipa.RepackOptions{
			CleanMetadata: true,
			NormalizeZip:  true,
		}, nil, inspected, bi.Verify, bi.VerifyFull)
		if err != nil {
			return wire.PackageDetails{}, err
		}
		details, err := s.inspectPackageDetails(updated, auth)
		if err != nil {
			return wire.PackageDetails{}, err
		}
		return s.attachPackageVersions(ctx, scope, mine, row.Id, details)
	}
	if inspected.CodeSign.CryptId == 0 {
		return wire.PackageDetails{}, fault.ActionUnavailable
	}
	if len(inspected.Sinfs) == 0 {
		if inspected.PortableManifest == ipa.PortableValid {
			updated := row
			if inspected.NeedsZipNormalization {
				var err error
				updated, err = s.repackCow(ctx, row, path, ipa.RepackOptions{NormalizeZip: true}, nil, inspected, bi.Verify, bi.VerifyFull)
				if err != nil {
					return wire.PackageDetails{}, err
				}
			}
			details, err := s.inspectPackageDetails(updated, auth)
			if err != nil {
				return wire.PackageDetails{}, err
			}
			return s.attachPackageVersions(ctx, scope, mine, row.Id, details)
		}
		return wire.PackageDetails{}, fault.ActionUnavailable
	}
	if auth.LookupKey == nil {
		if !auth.SessionUnlocked {
			return wire.PackageDetails{}, fault.SessionKeyRequired
		}
		if auth.LookupErr != nil {
			if lookupErr := auth.LookupErr(); lookupErr != nil {
				return wire.PackageDetails{}, lookupErr
			}
		}
		return wire.PackageDetails{}, fault.DrmKeyMissing
	}

	manifestBytes, origSinfs, verifiedStatus, err := extractUnbindRecipes(path, inspected, auth)
	if err != nil {
		return wire.PackageDetails{}, err
	}
	defer clear(manifestBytes)

	updated, err := s.repackCow(ctx, row, path, ipa.RepackOptions{
		RemoveSinfs:      true,
		CleanMetadata:    true,
		PortableManifest: manifestBytes,
		NormalizeZip:     true,
	}, origSinfs, inspected, verifiedStatus, true)
	if err != nil {
		return wire.PackageDetails{}, err
	}
	details, err := s.inspectPackageDetails(updated, auth)
	if err != nil {
		return wire.PackageDetails{}, err
	}
	return s.attachPackageVersions(ctx, scope, mine, row.Id, details)
}

func extractUnbindRecipes(path string, inspected ipa.Details, auth DetailsAuth) ([]byte, map[string][]byte, ipa.FairPlayVerifyStatus, error) {
	recipes := make([]ipa.PortableSinfRecipe, 0, len(inspected.Sinfs))
	defer func() {
		for i := range recipes {
			clear(recipes[i].InnerKey)
			clear(recipes[i].InnerIviv)
			clear(recipes[i].Righ)
		}
	}()
	origSinfs := make(map[string][]byte, len(inspected.Sinfs))
	aggregateVerify := ipa.FairPlayVerifyNone

	for _, item := range inspected.Sinfs {
		userVal, parseErr := strconv.ParseUint(item.UserHex, 16, 32)
		if parseErr != nil {
			return nil, nil, ipa.FairPlayVerifyNone, fault.InvalidIpa
		}
		keyId := uint32(item.KeyId)
		modelKey, ok := auth.LookupKey(uint32(userVal), keyId)
		if !ok {
			if auth.LookupErr != nil {
				if lookupErr := auth.LookupErr(); lookupErr != nil {
					return nil, nil, ipa.FairPlayVerifyNone, lookupErr
				}
			}
			return nil, nil, ipa.FairPlayVerifyNone, fault.DrmKeyMissing
		}
		recipe, matched, extractErr := applekit.ExtractSinfRecipe(item.Raw, uint32(userVal), keyId, modelKey)
		clear(modelKey[:])
		if extractErr != nil {
			recipe.Clear()
			return nil, nil, ipa.FairPlayVerifyNone, fault.InvalidIpa
		}
		if !matched {
			recipe.Clear()
			return nil, nil, ipa.FairPlayVerifyNone, fault.DrmKeyMissing
		}
		verifyStatus := inspected.VerifyFairPlayKey(path, item.Path, recipe.InnerKey)
		if verifyStatus == ipa.FairPlayVerifyMismatch || verifyStatus == ipa.FairPlayVerifyUnavailable {
			recipe.Clear()
			return nil, nil, ipa.FairPlayVerifyNone, fault.InvalidIpa
		}
		if verifyStatus == ipa.FairPlayVerifyUnverifiableLegacy || aggregateVerify == ipa.FairPlayVerifyNone {
			aggregateVerify = verifyStatus
		}
		recipes = append(recipes, ipa.PortableSinfRecipe{
			SinfPath:  item.Path,
			InnerKey:  bytes.Clone(recipe.InnerKey[:]),
			InnerIviv: bytes.Clone(recipe.InnerIviv[:]),
			Righ:      bytes.Clone(recipe.Righ),
		})
		recipe.Clear()
		origSinfs[item.Path] = item.Raw
	}

	manifestBytes, err := ipa.EncodePortableManifest(recipes)
	if err != nil {
		return nil, nil, ipa.FairPlayVerifyNone, err
	}
	return manifestBytes, origSinfs, aggregateVerify, nil
}

func (s *Service) repackCow(ctx context.Context, row db.PackageDetailRow, path string, opts ipa.RepackOptions, origSinfs map[string][]byte, baseInspected ipa.Details, baseVerify ipa.FairPlayVerifyStatus, baseVerifyFull bool) (db.PackageDetailRow, error) {
	tmpFile, err := os.CreateTemp(filepath.Dir(path), row.Id+".unbind-*.tmp")
	if err != nil {
		return row, err
	}
	tmpPath := tmpFile.Name()
	_ = tmpFile.Close()
	defer func() {
		if tmpPath != "" {
			_ = os.Remove(tmpPath)
		}
	}()

	repacked, err := ipa.RepackIpaWithHash(ctx, path, tmpPath, opts)
	if err != nil {
		return row, err
	}
	if !repacked.Changed && row.BlobSha256 != "" {
		return row, nil
	}
	newSha256, newSize := repacked.Sha256, repacked.Size
	if newSha256 == "" {
		newSha256, newSize, err = HashFile(tmpPath)
		if err != nil {
			return row, err
		}
	}
	var newInspected ipa.Details
	var newVerify ipa.FairPlayVerifyStatus
	var verifyFull, trusted bool
	if s.InspectPortable != nil {
		var inspErr error
		newInspected, newVerify, trusted, inspErr = s.InspectDownloadPortable(tmpPath, false)
		if inspErr != nil {
			return row, fault.InvalidIpa
		}
		verifyFull = newVerify != ipa.FairPlayVerifyNone
	} else {
		newInspected = applyRepackToDetails(baseInspected, opts)
		newVerify, verifyFull = baseVerify, baseVerifyFull
		if !verifyFull && row.Source != wire.PackageSourceImport && newInspected.CodeSign.CryptId != 0 && newInspected.PortableManifest == ipa.PortableValid {
			newVerify = newInspected.VerifyPortableRecipes(tmpPath)
			verifyFull = true
		}
		trusted = IsTrustedPortable(newInspected, newVerify)
	}
	cacheTrusted := trusted && row.Source != wire.PackageSourceImport
	oldBlob := row.BlobSha256
	if err := s.db.ReplacePackageBlob(ctx, row.Id, tmpPath, newSha256, newSize, newInspected.CodeSign.CdHash, &cacheTrusted, origSinfs); err != nil {
		return row, err
	}
	s.evictInspectCache(oldBlob)
	s.CacheInspection(newSha256, s.db.PackageFilePath(row.Id, newSha256), newInspected, newVerify, verifyFull)
	tmpPath = ""
	row.BlobSha256 = newSha256
	row.Size = newSize
	return row, nil
}
