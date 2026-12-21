package ipa

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"crypto/x509"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/hyperion-cs/appleseum/applekit/internal/bundle"
	"github.com/hyperion-cs/appleseum/applekit/internal/plistutil"
	"github.com/hyperion-cs/appleseum/applekit/internal/zipnorm"
	"github.com/klauspost/compress/flate"
)

const (
	MetadataAbsent  MetadataPrivacy = "absent"
	MetadataCatalog MetadataPrivacy = "catalog"
	MetadataAccount MetadataPrivacy = "account"

	FilePrivacyClean       FilePrivacy = "clean"
	FilePrivacySinfTraces  FilePrivacy = "sinf_traces"
	FilePrivacyAccountData FilePrivacy = "account_data"

	PortableAbsent  PortableManifestStatus = "absent"
	PortableValid   PortableManifestStatus = "valid"
	PortableInvalid PortableManifestStatus = "invalid"

	PortableManifestFilename = bundle.PortableManifestFilename
)

const (
	maxSinfFileBytes           = 65_536
	maxScInfoManifestBytes     = 1_048_576
	maxPortableManifestBytes   = 262_144
	maxItunesMetadataBytes     = 1_048_576
	maxCodeResourcesBytes      = 16_777_216
	portableManifestVersion    = 1
	fairPlayContentKeySize     = 16
	minSinfRightBytes          = 64
	sha256PreviewHexChars      = 16
	sinfZeroSignBytes          = 128
	uncompressedSinfPathSuffix = ".sinf"
	syntheticSinfOwnerName     = "Appleseum"
)

func openZipReader(path string) (*zip.ReadCloser, error) {
	archive, err := zip.OpenReader(path)
	if err != nil {
		return nil, err
	}
	archive.RegisterDecompressor(zip.Deflate, flate.NewReader)
	return archive, nil
}

// MetadataPrivacy classifies account traces inside iTunesMetadata.plist.
type MetadataPrivacy string

// FilePrivacy summarizes whether the IPA archive can be safely shared as a file.
type FilePrivacy string

// PortableManifestStatus reports whether AppleseumManifest.json is present and valid.
type PortableManifestStatus string

// PortableManifest stores account-neutral FairPlay ingredients in the root of a portable IPA.
type PortableManifest struct {
	Version int                  `json:"version"`
	Sinfs   []PortableSinfRecipe `json:"sinfs"`
}

// Clear wipes key and IV slices from PortableManifest.
func (m *PortableManifest) Clear() {
	if m == nil {
		return
	}
	for i := range m.Sinfs {
		clear(m.Sinfs[i].InnerKey)
		clear(m.Sinfs[i].InnerIviv)
		clear(m.Sinfs[i].Righ)
	}
	m.Sinfs = nil
}

// PortableSinfRecipe stores one app-only FairPlay key/rights tuple.
type PortableSinfRecipe struct {
	SinfPath  string `json:"sinfPath"`
	InnerKey  []byte `json:"innerKey"`
	InnerIviv []byte `json:"innerIviv"`
	Righ      []byte `json:"righ"`
}

// SinfRightField represents one 8-byte key/value entry inside a SINF righ atom.
type SinfRightField struct {
	Tag      string
	ValueHex string
	ValueDec int64
	Known    bool
}

// SinfDetails describes the visible atom tree of one .sinf entry in an IPA.
type SinfDetails struct {
	Path        string
	Size        int
	Format      string
	Scheme      string
	UserHex     string
	KeyId       uint32
	IvivHex     string
	Name        string
	Righ        []SinfRightField
	PrivSize    int
	PrivSha256  string
	SignSize    int
	SignZero    bool
	SignSha256  string
	Synthetic   bool
	ItemMatch   *bool
	VendorMatch *bool
	Raw         []byte
}

// Details holds the complete read-only inspection result of an IPA archive.
type Details struct {
	Metadata                 Metadata
	Platforms                []string
	ItemId                   int64
	ItemName                 string
	ArtistName               string
	ArtistId                 int64
	CodeSign                 CodeSignDetails
	MetadataPrivacy          MetadataPrivacy
	Privacy                  FilePrivacy
	AccountHint              string
	PortableManifest         PortableManifestStatus
	PortableManifestAtTail   bool
	PortableRecipeCount      int
	ManifestSinfPaths        []string
	ManifestReplicationCount int
	NeedsZipNormalization    bool
	Sinfs                    []SinfDetails

	appPrefix string
	mainProbe *machoVerifyProbe
}

func cloneBoolPtr(p *bool) *bool {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

// Clone returns a deep copy of d suitable for caching without retaining unexported Mach-O probe buffers.
func (d Details) Clone() Details {
	d.Platforms = slices.Clone(d.Platforms)
	d.ManifestSinfPaths = slices.Clone(d.ManifestSinfPaths)
	if len(d.Sinfs) > 0 {
		sinfs := make([]SinfDetails, len(d.Sinfs))
		for i, item := range d.Sinfs {
			item.Righ = slices.Clone(item.Righ)
			item.Raw = bytes.Clone(item.Raw)
			item.ItemMatch = cloneBoolPtr(item.ItemMatch)
			item.VendorMatch = cloneBoolPtr(item.VendorMatch)
			sinfs[i] = item
		}
		d.Sinfs = sinfs
	} else {
		d.Sinfs = nil
	}
	d.appPrefix = ""
	d.mainProbe = nil
	return d
}

// DeveloperUrl returns the public App Store developer page URL when artistId is positive.
func DeveloperUrl(artistId int64) string {
	if artistId <= 0 {
		return ""
	}
	return "https://apps.apple.com/developer/id" + strconv.FormatInt(artistId, 10)
}

// ArtistUrl returns the public App Store developer page URL when ArtistId is present.
func (d Details) ArtistUrl() string {
	return DeveloperUrl(d.ArtistId)
}

// RefreshExpiry recomputes time-dependent expiry flags against now.
func (d *Details) RefreshExpiry(now time.Time) {
	if d == nil {
		return
	}
	utc := now.UTC()
	if d.CodeSign.CertExpiresAt != "" {
		if exp, err := time.Parse(time.RFC3339, d.CodeSign.CertExpiresAt); err == nil {
			d.CodeSign.CertExpired = exp.Before(utc)
		}
	}
	if d.CodeSign.ProfileExpiresAt != "" {
		if exp, err := time.Parse(time.RFC3339, d.CodeSign.ProfileExpiresAt); err == nil {
			d.CodeSign.ProfileExpired = exp.Before(utc)
		}
	}
}

// InspectDetails reads app metadata, executable code signature, iTunes metadata privacy,
// AppleseumManifest.json status, SC_Info manifest, and all SINF trees without storing secrets.
func InspectDetails(ipaPath string) (Details, error) {
	return inspectDetailsAt(ipaPath, nil, time.Now().UTC())
}

func inspectDetailsWithRoots(ipaPath string, roots *x509.CertPool) (Details, error) {
	return inspectDetailsAt(ipaPath, roots, time.Now().UTC())
}

func inspectDetailsAt(ipaPath string, roots *x509.CertPool, now time.Time) (Details, error) {
	var details Details
	details.MetadataPrivacy = MetadataAbsent
	details.PortableManifest = PortableAbsent

	archive, err := openZipReader(ipaPath)
	if err != nil {
		return details, err
	}
	defer archive.Close()
	details.NeedsZipNormalization = zipnorm.NeedsNormalization(&archive.Reader)

	var appPrefix, executableName string
	var infoPlistFile, codeResourcesFile, profileFile, scManifestFile, itunesMetaFile, portableFile *zip.File
	var hasCodeResources bool
	var sinfFiles []*zip.File

	for _, f := range archive.File {
		if bundle.MainName(f.Name) != "" {
			infoPlistFile = f
			appPrefix = strings.TrimSuffix(f.Name, "Info.plist")
			break
		}
	}
	if infoPlistFile == nil {
		return details, errors.New("app Info.plist not found")
	}
	infoBytes, err := readZipBytes(infoPlistFile, maxMetadataBytes)
	if err != nil {
		return details, err
	}
	info, err := bundle.Decode(infoBytes)
	if err != nil {
		return details, err
	}
	if info.Bundle == "" || info.Version == "" || info.Executable == "" {
		return details, errors.New("missing bundle identifier, version, or executable")
	}
	executableName = info.Executable
	details.Metadata = Metadata{
		Bundle:         info.Bundle,
		Version:        info.Version,
		Name:           info.Name,
		DisplayVersion: info.DisplayVersion,
		MinimumOs:      info.MinimumOs,
		ReleasedAt:     bundle.ReleaseTime(archive.File, appPrefix, executableName),
	}

	execPath := appPrefix + executableName
	codeResourcesPath := appPrefix + "_CodeSignature/CodeResources"
	profilePath := appPrefix + "embedded.mobileprovision"
	scManifestPath := appPrefix + "SC_Info/Manifest.plist"
	var execFile *zip.File
	var hasWatchApp bool

	for _, f := range archive.File {
		switch {
		case f.Name == execPath:
			execFile = f
		case f.Name == codeResourcesPath:
			hasCodeResources = true
			codeResourcesFile = f
		case f.Name == profilePath:
			profileFile = f
		case f.Name == scManifestPath:
			scManifestFile = f
		case f.Name == "iTunesMetadata.plist":
			itunesMetaFile = f
		case f.Name == PortableManifestFilename:
			portableFile = f
		case bundle.IsWatchAppInfo(f.Name, appPrefix):
			hasWatchApp = true
		case isSinfEntry(f):
			sinfFiles = append(sinfFiles, f)
		}
	}
	details.Platforms = bundle.MergePlatforms(info.Platforms, hasWatchApp)

	if execFile == nil {
		return details, errors.New("main app executable not found")
	}
	var codeResourcesRaw []byte
	codeResourcesUnreadable := false
	if codeResourcesFile != nil {
		if raw, err := readZipBytes(codeResourcesFile, maxCodeResourcesBytes); err != nil {
			codeResourcesUnreadable = true
		} else {
			codeResourcesRaw = raw
		}
	}
	var profile parsedProfile
	if profileFile != nil {
		if rawProfile, err := readZipBytes(profileFile, maxProvisioningProfileBytes); err == nil {
			profile = parseProvisioningProfile(rawProfile)
		} else {
			profile = parsedProfile{present: true}
		}
	}
	execReader, err := execFile.Open()
	if err != nil {
		return details, err
	}
	codeSign, mainProbe, err := inspectMachoSignature(execReader, roots, hasCodeResources, profile, infoBytes, codeResourcesRaw, now)
	execReader.Close()
	if err != nil {
		return details, err
	}
	if codeResourcesUnreadable && codeSign.Integrity == CodeSignIntegrityMetadataMismatch {
		codeSign.Integrity = CodeSignIntegrityNone
	}
	details.CodeSign = codeSign
	details.appPrefix = appPrefix
	details.mainProbe = mainProbe

	var metaInfo itunesMetadataInfo
	if itunesMetaFile != nil {
		rawMeta, err := readZipBytes(itunesMetaFile, maxItunesMetadataBytes)
		if err != nil {
			details.MetadataPrivacy = MetadataAccount
		} else {
			metaInfo = inspectItunesMetadata(rawMeta)
			details.Metadata.VersionId = metaInfo.versionId
			details.MetadataPrivacy = metaInfo.privacy
			details.ItemId = metaInfo.itemId
			details.ItemName = metaInfo.itemName
			details.ArtistName = metaInfo.artistName
			details.ArtistId = metaInfo.artistId
		}
	}

	if portableFile != nil {
		if atTail, tailErr := isTailZipEntry(ipaPath, PortableManifestFilename); tailErr == nil {
			details.PortableManifestAtTail = atTail
		}
		rawPortable, err := readZipBytes(portableFile, maxPortableManifestBytes)
		if err != nil {
			details.PortableManifest = PortableInvalid
		} else {
			defer clear(rawPortable)
			count, ok := ValidatePortableManifest(rawPortable)
			if ok {
				details.PortableManifest = PortableValid
				details.PortableRecipeCount = count
			} else {
				details.PortableManifest = PortableInvalid
			}
		}
	}

	if scManifestFile != nil {
		if rawManifest, err := readZipBytes(scManifestFile, maxScInfoManifestBytes); err == nil {
			var doc struct {
				Paths       []string `plist:"SinfPaths"`
				Replication []string `plist:"SinfReplicationPaths"`
			}
			if _, err := plistutil.Unmarshal(rawManifest, &doc); err == nil {
				for _, rel := range doc.Paths {
					details.ManifestSinfPaths = append(details.ManifestSinfPaths, path.Clean(appPrefix+rel))
				}
				details.ManifestReplicationCount = len(doc.Replication)
			}
		}
	}

	slices.SortFunc(sinfFiles, func(a, b *zip.File) int {
		return strings.Compare(a.Name, b.Name)
	})
	for _, f := range sinfFiles {
		rawSinf, err := readZipBytes(f, maxSinfFileBytes)
		if err != nil {
			continue
		}
		sinfDetail, err := parseSinfDetails(f.Name, rawSinf, metaInfo.itemId, metaInfo.vendorId)
		if err != nil {
			continue
		}
		details.Sinfs = append(details.Sinfs, sinfDetail)
	}
	details.AccountHint = buildAccountHint(metaInfo.accountHint, details.Sinfs)
	switch {
	case details.MetadataPrivacy == MetadataAccount:
		details.Privacy = FilePrivacyAccountData
	case len(sinfFiles) > 0:
		details.Privacy = FilePrivacySinfTraces
	default:
		details.Privacy = FilePrivacyClean
	}
	return details, nil
}

// ValidatePortableManifest checks schema and sizes of AppleseumManifest.json.
func ValidatePortableManifest(raw []byte) (int, bool) {
	doc, ok := parseAndValidatePortableManifest(raw)
	count := len(doc.Sinfs)
	doc.Clear()
	if !ok {
		return 0, false
	}
	return count, true
}

func parseAndValidatePortableManifest(raw []byte) (PortableManifest, bool) {
	var doc PortableManifest
	if err := json.Unmarshal(raw, &doc); err != nil {
		return PortableManifest{}, false
	}
	if doc.Version != portableManifestVersion || len(doc.Sinfs) == 0 {
		doc.Clear()
		return PortableManifest{}, false
	}
	seen := make(map[string]bool, len(doc.Sinfs))
	for _, item := range doc.Sinfs {
		if !strings.HasPrefix(item.SinfPath, "Payload/") || !strings.HasSuffix(item.SinfPath, uncompressedSinfPathSuffix) ||
			strings.Contains(item.SinfPath, "\\") || path.Clean(item.SinfPath) != item.SinfPath || seen[item.SinfPath] {
			doc.Clear()
			return PortableManifest{}, false
		}
		seen[item.SinfPath] = true
		if len(item.InnerKey) != fairPlayContentKeySize || len(item.InnerIviv) != fairPlayContentKeySize {
			doc.Clear()
			return PortableManifest{}, false
		}
		if len(item.Righ) < minSinfRightBytes || len(item.Righ)%8 != 0 {
			doc.Clear()
			return PortableManifest{}, false
		}
	}
	return doc, true
}

func isSinfEntry(f *zip.File) bool {
	return f != nil && strings.HasPrefix(f.Name, "Payload/") && strings.HasSuffix(f.Name, uncompressedSinfPathSuffix) && !f.FileInfo().IsDir()
}

func readZipBytes(f *zip.File, limit int64) ([]byte, error) {
	if f.UncompressedSize64 > uint64(limit) {
		return nil, fmt.Errorf("zip entry %q too large", f.Name)
	}
	rc, err := f.Open()
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	data, err := io.ReadAll(io.LimitReader(rc, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("zip entry %q exceeds limit", f.Name)
	}
	return data, nil
}

type itunesMetadataInfo struct {
	privacy     MetadataPrivacy
	itemId      int64
	itemName    string
	vendorId    int64
	artistId    int64
	artistName  string
	accountHint string
	versionId   string
}

func inspectItunesMetadata(raw []byte) itunesMetadataInfo {
	var fields map[string]any
	if _, err := plistutil.Unmarshal(raw, &fields); err != nil {
		return itunesMetadataInfo{privacy: MetadataAccount}
	}
	info := itunesMetadataInfo{
		privacy:     MetadataCatalog,
		itemId:      plistInt64(fields["itemId"]),
		vendorId:    plistInt64(fields["vendorId"]),
		artistId:    plistInt64(fields["artistId"]),
		accountHint: extractMetadataAccountHint(fields),
		versionId:   bundle.FormatPositiveNumber(fields["softwareVersionExternalIdentifier"]),
	}
	if name, ok := fields["itemName"].(string); ok {
		info.itemName = strings.TrimSpace(name)
	}
	if info.itemName == "" {
		if name, ok := fields["playlistName"].(string); ok {
			info.itemName = strings.TrimSpace(name)
		}
	}
	if name, ok := fields["artistName"].(string); ok {
		info.artistName = strings.TrimSpace(name)
	}
	for _, key := range bundle.AccountMetadataKeys {
		if _, exists := fields[key]; exists {
			info.privacy = MetadataAccount
			return info
		}
	}
	return info
}

func extractMetadataAccountHint(fields map[string]any) string {
	for _, key := range []string{"appleId", "apple-id", "AppleID", "userName", "UserName"} {
		if value, ok := fields[key].(string); ok {
			if trimmed := strings.TrimSpace(value); trimmed != "" {
				return trimmed
			}
		}
	}
	for _, dlKey := range []string{"com.apple.iTunesStore.downloadInfo", "downloadInfo"} {
		dlInfo, ok := fields[dlKey].(map[string]any)
		if !ok {
			continue
		}
		if accInfo, ok := dlInfo["accountInfo"].(map[string]any); ok {
			for _, key := range []string{"AppleID", "appleId", "userName"} {
				if value, ok := accInfo[key].(string); ok {
					if trimmed := strings.TrimSpace(value); trimmed != "" {
						return trimmed
					}
				}
			}
		}
	}
	return ""
}

func buildAccountHint(metaHint string, sinfs []SinfDetails) string {
	var parts []string
	if metaHint != "" {
		parts = append(parts, metaHint)
	}
	if len(sinfs) > 0 {
		sinfName := strings.TrimSpace(sinfs[0].Name)
		if sinfName != "" && sinfName != syntheticSinfOwnerName && !strings.EqualFold(sinfName, metaHint) {
			parts = append(parts, sinfName)
		}
		if sinfs[0].UserHex != "" {
			parts = append(parts, "0x"+sinfs[0].UserHex)
		}
	}
	return strings.Join(parts, "; ")
}

func plistInt64(v any) int64 {
	switch n := v.(type) {
	case int64:
		return n
	case uint64:
		if n > 9_223_372_036_854_775_807 {
			return 0
		}
		return int64(n)
	case int:
		return int64(n)
	case string:
		if parsed, err := strconv.ParseInt(n, 10, 64); err == nil {
			return parsed
		}
	}
	return 0
}

type boxAtom struct {
	tag  string
	data []byte
}

func parseSinfBoxes(raw []byte) ([]boxAtom, error) {
	var out []boxAtom
	for pos := 0; pos < len(raw); {
		if len(raw)-pos < 8 {
			return nil, errors.New("truncated SINF box")
		}
		size := uint64(binary.BigEndian.Uint32(raw[pos:]))
		if size < 8 || size > uint64(len(raw)-pos) {
			return nil, errors.New("invalid SINF box size")
		}
		next := pos + int(size)
		out = append(out, boxAtom{
			tag:  string(raw[pos+4 : pos+8]),
			data: raw[pos+8 : next],
		})
		pos = next
	}
	return out, nil
}

func parseSinfDetails(sinfPath string, raw []byte, itemId, vendorId int64) (SinfDetails, error) {
	roots, err := parseSinfBoxes(raw)
	if err != nil || len(roots) != 1 || roots[0].tag != "sinf" {
		return SinfDetails{}, errors.New("invalid SINF root")
	}
	outer, err := parseSinfBoxes(roots[0].data)
	if err != nil {
		return SinfDetails{}, err
	}
	detail := SinfDetails{
		Path: sinfPath,
		Size: len(raw),
		Raw:  bytes.Clone(raw),
	}
	var hasTranZero bool
	for _, item := range outer {
		switch item.tag {
		case "frma":
			detail.Format = cleanFourCc(item.data)
		case "schm":
			detail.Scheme = formatSchemeAtom(item.data)
		case "sign":
			detail.SignSize = len(item.data)
			detail.SignZero = len(item.data) >= sinfZeroSignBytes && isAllZero(item.data)
			sum := sha256.Sum256(item.data)
			detail.SignSha256 = hex.EncodeToString(sum[:])[:sha256PreviewHexChars]
		case "schi":
			scheme, err := parseSinfBoxes(item.data)
			if err != nil {
				return SinfDetails{}, err
			}
			for _, sub := range scheme {
				switch sub.tag {
				case "user":
					detail.UserHex = hex.EncodeToString(sub.data)
				case "key ":
					if len(sub.data) == 4 {
						detail.KeyId = binary.BigEndian.Uint32(sub.data)
					}
				case "iviv":
					detail.IvivHex = hex.EncodeToString(sub.data)
				case "name":
					if end := bytes.IndexByte(sub.data, 0); end >= 0 {
						detail.Name = string(sub.data[:end])
					} else {
						detail.Name = string(sub.data)
					}
				case "righ":
					detail.Righ, hasTranZero = parseRighFields(sub.data, itemId, vendorId, &detail)
				case "priv":
					detail.PrivSize = len(sub.data)
					sum := sha256.Sum256(sub.data)
					detail.PrivSha256 = hex.EncodeToString(sum[:])[:sha256PreviewHexChars]
				}
			}
		}
	}
	detail.Synthetic = detail.SignZero && hasTranZero
	return detail, nil
}

func parseRighFields(data []byte, itemId, vendorId int64, detail *SinfDetails) ([]SinfRightField, bool) {
	if len(data)%8 != 0 {
		return nil, false
	}
	fields := make([]SinfRightField, 0, len(data)/8)
	hasTranZero := false
	for off := 0; off < len(data); off += 8 {
		tagRaw := data[off : off+4]
		val := binary.BigEndian.Uint32(data[off+4 : off+8])
		known := isPrintableAscii(tagRaw)
		tag := string(tagRaw)
		if !known {
			tag = "0x" + hex.EncodeToString(tagRaw)
		}
		fields = append(fields, SinfRightField{
			Tag:      tag,
			ValueHex: fmt.Sprintf("0x%08x", val),
			ValueDec: int64(val),
			Known:    known,
		})
		switch tag {
		case "tran":
			hasTranZero = val == 0
		case "song":
			if itemId > 0 {
				match := val == uint32(itemId)
				detail.ItemMatch = &match
			}
		case "veID":
			if vendorId > 0 {
				match := val == uint32(vendorId)
				detail.VendorMatch = &match
			}
		}
	}
	return fields, hasTranZero
}

func formatSchemeAtom(data []byte) string {
	if len(data) == 12 && isPrintableAscii(data[4:8]) {
		flags := binary.BigEndian.Uint32(data[0:4])
		ver := binary.BigEndian.Uint32(data[8:12])
		if flags == 0 && ver == 0 {
			return string(data[4:8])
		}
		return fmt.Sprintf("%s (0x%08x / 0x%08x)", string(data[4:8]), flags, ver)
	}
	return cleanFourCc(data)
}

func cleanFourCc(data []byte) string {
	if isPrintableAscii(data) {
		return string(data)
	}
	return hex.EncodeToString(data)
}

func isPrintableAscii(data []byte) bool {
	if len(data) == 0 {
		return false
	}
	for _, b := range data {
		if b < 0x20 || b > 0x7e {
			return false
		}
	}
	return true
}

func isAllZero(data []byte) bool {
	for _, b := range data {
		if b != 0 {
			return false
		}
	}
	return true
}
