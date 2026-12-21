package library

import (
	"cmp"
	"context"
	"os"
	"strings"

	"github.com/hyperion-cs/appleseum/applekit/ipa"

	"appleseum/backend/internal/db"
	"appleseum/backend/internal/fault"
	"appleseum/backend/internal/wire"
)

// Preflight inspects a selection of ready library packages along two orthogonal axes
// (FairPlay binding and Apple signature/CodeDirectory integrity) before hosting or exporting.
func (s *Service) Preflight(ctx context.Context, scope db.Scope, input wire.Selection, auth DetailsAuth, keys []wire.DrmKeySummary, currentAccountUserHex string) (wire.HostingPreflight, error) {
	if auth.Clear != nil {
		defer auth.Clear()
	}
	entries, records, err := s.readyRecords(ctx, scope, input)
	if err != nil {
		return wire.HostingPreflight{}, err
	}
	recordsById := make(map[string]db.ExportRecord, len(records))
	for _, rec := range records {
		recordsById[rec.Id] = rec
	}

	s.files.RLock()
	defer s.files.RUnlock()

	items := make([]wire.HostingPreflightItem, 0, len(entries))
	for _, entry := range entries {
		path := s.db.PackageFilePath(entry.Id, entry.BlobSha256)
		info, statErr := os.Stat(path)
		if statErr != nil || !info.Mode().IsRegular() {
			return wire.HostingPreflight{}, fault.MissingPackage
		}
		bi, inspectErr := s.InspectBlob(entry.BlobSha256, path)
		if inspectErr != nil {
			return wire.HostingPreflight{}, fault.InvalidIpa
		}
		inspected := bi.Details

		fpClass := wire.PreflightMissingLicense
		sinfUserHex := ""
		canUnbind := false
		switch {
		case inspected.CodeSign.CryptId == 0:
			fpClass = wire.PreflightOpen
		case inspected.PortableManifest == ipa.PortableValid && len(inspected.Sinfs) == 0:
			fpClass = wire.PreflightPortable
		case len(inspected.Sinfs) > 0:
			fpClass = wire.PreflightBound
			sinfUserHex = strings.ToLower(inspected.Sinfs[0].UserHex)
			_, canUnbind = verifySinfList(path, &inspected, auth, false)
		}

		sigStatus := wire.PreflightSignature(inspected.CodeSign.Installability())

		rec := recordsById[entry.Id]
		items = append(items, wire.HostingPreflightItem{
			Id:                     entry.Id,
			Name:                   cmp.Or(rec.CustomName, rec.Name),
			Icon:                   IconUrl(rec.Icon),
			CanManage:              scope.Owns(entry.Owner),
			FairPlay:               fpClass,
			SinfUserHex:            sinfUserHex,
			AccountHint:            inspected.AccountHint,
			CanUnbind:              canUnbind,
			Signature:              sigStatus,
			CodeSignStatus:         wire.CodeSignStatus(inspected.CodeSign.Status),
			CodeSignIntegrity:      wire.CodeSignIntegrity(inspected.CodeSign.Integrity),
			HasProvisioningProfile: inspected.CodeSign.HasProvisioningProfile,
			ProfileType:            wire.ProvisioningProfileType(inspected.CodeSign.ProfileType),
			ProfileDeviceCount:     inspected.CodeSign.ProfileDeviceCount,
			ProfileExpired:         inspected.CodeSign.ProfileExpired,
			CertExpired:            inspected.CodeSign.CertExpired,
		})
	}

	if keys == nil {
		keys = []wire.DrmKeySummary{}
	}
	return wire.HostingPreflight{
		Items:                 items,
		Keys:                  keys,
		CurrentAccountUserHex: strings.ToLower(currentAccountUserHex),
	}, nil
}
