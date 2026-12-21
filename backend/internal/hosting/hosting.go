// Package hosting decides what a hosting session holds: it starts and stops
// hosting sessions and lists the files an installation manifest offers.
package hosting

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"

	applehosting "github.com/hyperion-cs/appleseum/applekit/hosting"
	"github.com/hyperion-cs/appleseum/applekit/ipa"

	"appleseum/backend/internal/db"
	"appleseum/backend/internal/fault"
	"appleseum/backend/internal/wire"
)

const (
	maxHostingsPerOwner = 8
)

// Owner is who a hosting session belongs to; it outlives the browser session that started it.
type Owner struct{ Id, Name string }

func formatTargetAccount(label string, dsid uint64, user uint32) string {
	hexUser := fmt.Sprintf("0x%08x", user)
	name := strings.TrimSpace(label)
	if name == "" && dsid != 0 {
		name = strconv.FormatUint(dsid, 10)
	}
	if name == "" {
		return hexUser
	}
	return name + "; " + hexUser
}

// StartParams configures one call to Start.
type StartParams struct {
	LibScope       db.Scope
	HostingScope   db.Scope
	Owner          Owner
	SessionId      string
	Selection      wire.Selection
	AutoStop       bool
	ReplaceId      string
	ResolveTarget  func() (ipa.TargetKey, error)
	InspectDetails func(blobSha256, path string) (ipa.Details, error)
}

// Start hosts the selected published files under one link, synthesizing
// account-bound .sinf blobs for any portable files in the selection.
// Only one version per app may be included in a hosting session.
func Start(ctx context.Context, s *db.Db, p StartParams) (wire.Hosting, error) {
	entries, err := s.SelectReadyEntries(ctx, p.LibScope, p.Selection)
	if err != nil {
		return wire.Hosting{}, err
	}
	if len(entries) == 0 {
		return wire.Hosting{}, fault.InvalidSelection
	}
	seenGroups := make(map[string]bool, len(entries))
	ids := make([]string, len(entries))
	var hostingSinfs map[string]map[string][]byte
	var target ipa.TargetKey
	targetResolved := false
	defer target.Clear()
	boundHint := ""
	boundConflict := false

	for i, entry := range entries {
		if entry.Status != wire.Done {
			return wire.Hosting{}, fault.ActionUnavailable
		}
		if entry.GroupKey != "" {
			if seenGroups[entry.GroupKey] {
				return wire.Hosting{}, fault.InvalidSelection
			}
			seenGroups[entry.GroupKey] = true
		}
		path := s.PackageFilePath(entry.Id, entry.BlobSha256)
		if _, err := os.Stat(path); err != nil {
			return wire.Hosting{}, fault.MissingPackage
		}
		ids[i] = entry.Id

		synthesized, hasManifest, synthErr := ipa.ReadAndSynthesizePortableSinfs(path, &target, &targetResolved, p.ResolveTarget)
		if synthErr != nil {
			if errors.Is(synthErr, ipa.ErrInvalidPortableManifest) {
				return wire.Hosting{}, fault.InvalidIpa
			}
			return wire.Hosting{}, synthErr
		}
		if !hasManifest {
			if !boundConflict {
				inspect := p.InspectDetails
				if inspect == nil {
					inspect = func(_, p string) (ipa.Details, error) { return ipa.InspectDetails(p) }
				}
				if inspected, err := inspect(entry.BlobSha256, path); err == nil && len(inspected.Sinfs) > 0 && inspected.AccountHint != "" {
					if boundHint == "" {
						boundHint = inspected.AccountHint
					} else if boundHint != inspected.AccountHint {
						boundConflict = true
					}
				}
			}
			continue
		}
		if hostingSinfs == nil {
			hostingSinfs = make(map[string]map[string][]byte)
		}
		hostingSinfs[entry.Id] = synthesized
	}

	var targetDsid, targetAccount string
	if targetResolved {
		targetDsid = strconv.FormatUint(target.Dsid, 10)
		targetAccount = formatTargetAccount(target.Label, target.Dsid, target.User)
	} else if boundHint != "" && !boundConflict {
		targetAccount = boundHint
	}

	h := db.NewHosting{
		Id:            db.NewId(),
		ReplaceId:     p.ReplaceId,
		SessionId:     p.SessionId,
		Owner:         p.Owner.Id,
		Name:          p.Owner.Name,
		TargetDsid:    targetDsid,
		TargetAccount: targetAccount,
		AutoStop:      p.AutoStop,
		Packages:      ids,
		Limit:         maxHostingsPerOwner,
		Sinfs:         hostingSinfs,
	}
	id, err := s.CreateHosting(ctx, p.HostingScope, h)
	if err != nil {
		return wire.Hosting{}, err
	}
	return s.Hosting(ctx, p.HostingScope, id)
}

// ManifestApps lists the hosting session's apps with the paths of their files.
func ManifestApps(ctx context.Context, s *db.Db, hostingId string, sharedFallback bool) ([]applehosting.App, []db.HostedFile, []Package, error) {
	files, err := s.HostedFiles(ctx, hostingId, sharedFallback)
	if err != nil {
		return nil, nil, nil, err
	}
	if len(files) == 0 {
		return nil, nil, nil, fault.NotFound
	}
	apps := make([]applehosting.App, len(files))
	packages := make([]Package, len(files))
	for i, file := range files {
		size := file.Size
		sinfs, err := s.HostingPackageSinfs(ctx, hostingId, file.Id)
		if err != nil {
			return nil, nil, nil, err
		}
		if len(sinfs) > 0 {
			overlay, err := ipa.OpenSinfOverlay(s.PackageFilePath(file.Id, file.BlobSha256), sinfs)
			if err != nil {
				return nil, nil, nil, err
			}
			size = overlay.Size()
			overlay.Close()
		}
		packages[i] = Package{Id: file.Id, Size: size}
		apps[i] = applehosting.App{Metadata: ipa.Metadata{Bundle: file.Bundle, Version: file.Version, Name: file.Name}, Path: FilePath(hostingId, file.Id)}
	}
	return apps, files, packages, nil
}

func FilePath(hostingId, fileId string) string {
	return "/packages/" + hostingId + "/" + fileId + ".ipa"
}

func IconPath(hostingId, fileId string) string {
	return "/packages/" + hostingId + "/" + fileId + ".png"
}

func ManifestPath(hostingId string) string { return "/manifests/" + hostingId + ".plist" }

// File returns the path and any overlay SINF entries for a file in an active hosting session.
func File(ctx context.Context, s *db.Db, hostingId, fileId string) (string, map[string][]byte, error) {
	blobSha256, err := s.HostedPackageBlob(ctx, hostingId, fileId)
	if err != nil {
		return "", nil, err
	}
	sinfs, err := s.HostingPackageSinfs(ctx, hostingId, fileId)
	if err != nil {
		return "", nil, err
	}
	return s.PackageFilePath(fileId, blobSha256), sinfs, nil
}
