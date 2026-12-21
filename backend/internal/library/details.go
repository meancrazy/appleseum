package library

import (
	"cmp"
	"context"
	"os"
	"strconv"
	"strings"

	"github.com/hyperion-cs/appleseum/applekit"
	"github.com/hyperion-cs/appleseum/applekit/ipa"

	"appleseum/backend/internal/db"
	"appleseum/backend/internal/fault"
	"appleseum/backend/internal/wire"
)

// DetailsAuth provides request-scoped keyring lookup for live SINF priv verification.
type DetailsAuth struct {
	SessionUnlocked      bool
	CurrentAccountHasKey bool
	HasAnyReadyKey       bool
	LookupKey            func(user, keyId uint32) ([16]byte, bool)
	LookupUser           func(user uint32) (label string, current, inKeyring bool)
	LookupErr            func() error
	Clear                func()
}

// Details inspects one ready package in the caller's visible library and returns
// its code-signature, FairPlay orthogonal facts, visible SINF structure, and sibling versions.
func (s *Service) Details(ctx context.Context, scope db.Scope, mine bool, id string, auth DetailsAuth) (wire.PackageDetails, error) {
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

	s.files.RLock()
	defer s.files.RUnlock()

	details, err := s.inspectPackageDetails(row, auth)
	if err != nil {
		return wire.PackageDetails{}, err
	}
	return s.attachPackageVersions(ctx, scope, mine, row.Id, details)
}

// Rename sets or clears a user-defined display name for a non-product bundle in the library.
func (s *Service) Rename(ctx context.Context, scope db.Scope, mine bool, id, name string, auth DetailsAuth) (wire.PackageDetails, error) {
	if auth.Clear != nil {
		defer auth.Clear()
	}
	if !scope.CanRename() {
		return wire.PackageDetails{}, fault.ReadOnly
	}
	row, err := s.db.PackageDetailRecord(ctx, scope, id)
	if err != nil {
		return wire.PackageDetails{}, err
	}
	if row.Status != wire.Done || row.ProductId != "" || row.Bundle == "" {
		return wire.PackageDetails{}, fault.ActionUnavailable
	}
	trimmed := strings.TrimSpace(name)
	defName := strings.TrimSpace(row.Name)
	if scope.Public && !scope.Service && scope.SharedLibrary {
		rootName, err := s.db.BundleRootCustomName(ctx, row.Bundle)
		if err != nil {
			return wire.PackageDetails{}, err
		}
		if rootName = strings.TrimSpace(rootName); rootName != "" {
			defName = rootName
		}
	}
	if trimmed == defName {
		trimmed = ""
	}
	if err := s.db.SetBundleCustomName(ctx, scope, row.Bundle, trimmed); err != nil {
		return wire.PackageDetails{}, err
	}
	auth.Clear = nil
	return s.Details(ctx, scope, mine, id, auth)
}

func (s *Service) attachPackageVersions(ctx context.Context, scope db.Scope, mine bool, id string, details wire.PackageDetails) (wire.PackageDetails, error) {
	versions, err := s.db.PackageVersions(ctx, scope, mine, id)
	if err != nil {
		return wire.PackageDetails{}, err
	}
	details.Versions = versions
	return details, nil
}

func (s *Service) inspectPackageDetails(row db.PackageDetailRow, auth DetailsAuth) (wire.PackageDetails, error) {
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

	sinfState := wire.SinfAbsent
	if len(inspected.Sinfs) > 0 {
		sinfState = wire.SinfSynthetic
		for _, item := range inspected.Sinfs {
			if !item.Synthetic {
				sinfState = wire.SinfBound
				break
			}
		}
	}

	recipeState := wire.RecipeAbsent
	if inspected.PortableManifest == ipa.PortableValid {
		recipeState = wire.RecipeReady
	}

	manifestPaths := inspected.ManifestSinfPaths
	if manifestPaths == nil {
		manifestPaths = []string{}
	}

	sinfs, allSinfsVerified := verifySinfList(path, &inspected, auth, true)

	var portableVerify wire.FairPlayVerifyStatus
	if inspected.PortableManifest == ipa.PortableValid {
		if bi.VerifyFull {
			portableVerify = wire.FairPlayVerifyStatus(bi.Verify)
		} else {
			computed := inspected.VerifyPortableRecipes(path)
			portableVerify = wire.FairPlayVerifyStatus(computed)
			s.CacheInspection(row.BlobSha256, path, inspected, computed, true)
		}
	}

	platforms := inspected.Platforms
	if platforms == nil {
		platforms = []string{}
	}

	encrypted := inspected.CodeSign.CryptId != 0
	return wire.PackageDetails{
		Id:           row.Id,
		AppId:        row.AppId,
		Source:       row.Source,
		SourceStore:  row.SourceStore,
		Name:         row.Name,
		CustomName:   row.CustomName,
		Bundle:       cmp.Or(row.Bundle, inspected.Metadata.Bundle),
		Developer:    inspected.ArtistName,
		DeveloperUrl: inspected.ArtistUrl(),
		Version:      cmp.Or(row.Version, inspected.Metadata.DisplayVersion),
		MinimumOs:    cmp.Or(row.MinimumOs, inspected.Metadata.MinimumOs),
		Platforms:    platforms,
		ReleasedAt:   cmp.Or(row.ReleasedAt, inspected.Metadata.ReleasedAt),
		Size:         row.Size,
		CreatedAt:    row.CreatedAt,
		CanManage:    row.CanManage,
		CanRename:    row.CanRename,
		CodeSign: wire.CodeSignDetails{
			Status:                 wire.CodeSignStatus(inspected.CodeSign.Status),
			Integrity:              wire.CodeSignIntegrity(inspected.CodeSign.Integrity),
			Signature:              wire.PreflightSignature(inspected.CodeSign.Installability()),
			Signer:                 inspected.CodeSign.Signer,
			Issuer:                 inspected.CodeSign.Issuer,
			TeamId:                 inspected.CodeSign.TeamId,
			Identifier:             inspected.CodeSign.Identifier,
			HasCodeResources:       inspected.CodeSign.HasCodeResources,
			HasProvisioningProfile: inspected.CodeSign.HasProvisioningProfile,
			ProfileType:            wire.ProvisioningProfileType(inspected.CodeSign.ProfileType),
			ProfileDeviceCount:     inspected.CodeSign.ProfileDeviceCount,
			ProfileExpiresAt:       inspected.CodeSign.ProfileExpiresAt,
			ProfileExpired:         inspected.CodeSign.ProfileExpired,
			CertExpiresAt:          inspected.CodeSign.CertExpiresAt,
			CertExpired:            inspected.CodeSign.CertExpired,
			HasPreEncryptHashes:    inspected.CodeSign.HasPreEncryptHashes,
		},
		FairPlay: wire.FairPlayStatus{
			Encrypted:                encrypted,
			Sinf:                     sinfState,
			Recipe:                   recipeState,
			CanUnbind:                encrypted && len(inspected.Sinfs) > 0 && allSinfsVerified,
			CanBindCurrentAccount:    encrypted && auth.CurrentAccountHasKey,
			CanBindAnyAccount:        encrypted && (auth.CurrentAccountHasKey || auth.HasAnyReadyKey),
			Metadata:                 wire.MetadataPrivacy(inspected.MetadataPrivacy),
			Privacy:                  wire.FilePrivacy(inspected.Privacy),
			AccountHint:              inspected.AccountHint,
			PortableManifest:         wire.PortableManifestStatus(inspected.PortableManifest),
			PortableRecipeCount:      inspected.PortableRecipeCount,
			PortableVerify:           portableVerify,
			ManifestSinfPaths:        manifestPaths,
			ManifestReplicationCount: inspected.ManifestReplicationCount,
		},
		Sinfs: sinfs,
	}, nil
}

func verifySinf(path string, inspected *ipa.Details, item ipa.SinfDetails, auth DetailsAuth) (wire.SinfDetails, bool) {
	var keyMatched, userCurrent, userInKeyring bool
	var userLabel string
	var privVerified *bool
	var machoVerify wire.FairPlayVerifyStatus
	if userVal, parseErr := strconv.ParseUint(item.UserHex, 16, 32); parseErr == nil {
		user := uint32(userVal)
		if auth.LookupUser != nil {
			userLabel, userCurrent, userInKeyring = auth.LookupUser(user)
		}
		if auth.LookupKey != nil {
			keyId := item.KeyId
			if modelKey, ok := auth.LookupKey(user, keyId); ok {
				keyMatched = true
				contentKey, verified, verifyErr := applekit.ExtractSinfContentKey(item.Raw, user, keyId, modelKey)
				clear(modelKey[:])
				if verifyErr == nil {
					privVerified = &verified
					if verified {
						machoVerify = wire.FairPlayVerifyStatus(inspected.VerifyFairPlayKey(path, item.Path, contentKey))
					}
				}
				clear(contentKey[:])
			}
		}
	}
	verified := privVerified != nil && *privVerified && machoVerify != wire.FairPlayVerifyMismatch && machoVerify != wire.FairPlayVerifyUnavailable
	righ := make([]wire.SinfRightField, 0, len(item.Righ))
	for _, field := range item.Righ {
		righ = append(righ, wire.SinfRightField{
			Tag:      field.Tag,
			ValueHex: field.ValueHex,
			ValueDec: field.ValueDec,
			Known:    field.Known,
		})
	}
	return wire.SinfDetails{
		Path:          item.Path,
		Size:          item.Size,
		Format:        item.Format,
		Scheme:        item.Scheme,
		UserHex:       item.UserHex,
		KeyId:         int64(item.KeyId),
		IvivHex:       item.IvivHex,
		Name:          item.Name,
		Righ:          righ,
		PrivSize:      item.PrivSize,
		PrivSha256:    item.PrivSha256,
		SignSize:      item.SignSize,
		SignZero:      item.SignZero,
		SignSha256:    item.SignSha256,
		Synthetic:     item.Synthetic,
		ItemMatch:     item.ItemMatch,
		VendorMatch:   item.VendorMatch,
		KeyMatched:    keyMatched,
		PrivVerified:  privVerified,
		MachoVerify:   machoVerify,
		UserCurrent:   userCurrent,
		UserInKeyring: userInKeyring,
		UserLabel:     userLabel,
	}, verified
}

func verifySinfList(path string, inspected *ipa.Details, auth DetailsAuth, buildWire bool) ([]wire.SinfDetails, bool) {
	allSinfsVerified := len(inspected.Sinfs) > 0
	var sinfs []wire.SinfDetails
	if buildWire {
		sinfs = make([]wire.SinfDetails, 0, len(inspected.Sinfs))
	}
	for _, item := range inspected.Sinfs {
		detail, ok := verifySinf(path, inspected, item, auth)
		if !ok {
			allSinfsVerified = false
		}
		if buildWire {
			sinfs = append(sinfs, detail)
		}
	}
	return sinfs, allSinfsVerified
}
