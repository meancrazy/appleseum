package ipa

import (
	"archive/zip"
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"os"
	"path"
	"slices"
	"strings"

	"github.com/hyperion-cs/appleseum/applekit/internal/bundle"
	"github.com/hyperion-cs/appleseum/applekit/internal/fairplay"
)

const (
	FairPlayVerifyNone               FairPlayVerifyStatus = ""
	FairPlayVerifyVerified           FairPlayVerifyStatus = "verified"
	FairPlayVerifyMismatch           FairPlayVerifyStatus = "mismatch"
	FairPlayVerifyUnverifiableLegacy FairPlayVerifyStatus = "unverifiable_legacy"
	FairPlayVerifyUnavailable        FairPlayVerifyStatus = "unavailable"
)

const (
	scInfoDirSegment = "/SC_Info/"
)

var (
	// ErrInvalidPortableManifest indicates an existing AppleseumManifest.json failed validation or decoding.
	ErrInvalidPortableManifest = errors.New("ipa: invalid AppleseumManifest.json")
)

// FairPlayVerifyStatus reports whether a FairPlay content key decrypts sampled Mach-O pages
// to match CodeDirectory.preEncryptOffset.
type FairPlayVerifyStatus string

// VerifyFairPlayKey verifies innerKey against the Mach-O executable corresponding to sinfPath
// inside ipaPath using cached inspection state when available.
func (d *Details) VerifyFairPlayKey(ipaPath, sinfPath string, innerKey [16]byte) FairPlayVerifyStatus {
	archive, err := openZipReader(ipaPath)
	if err != nil {
		return FairPlayVerifyUnavailable
	}
	defer archive.Close()

	var cachedPrefix string
	var cachedProbe *machoVerifyProbe
	if d != nil {
		cachedPrefix = d.appPrefix
		cachedProbe = d.mainProbe
	}
	return verifyKeyInArchive(archive.File, cachedPrefix, cachedProbe, sinfPath, innerKey)
}

// VerifyFairPlayKey opens ipaPath and verifies innerKey against the Mach-O executable
// corresponding to sinfPath.
func VerifyFairPlayKey(ipaPath, sinfPath string, innerKey [16]byte) (FairPlayVerifyStatus, error) {
	archive, err := openZipReader(ipaPath)
	if err != nil {
		return FairPlayVerifyUnavailable, err
	}
	defer archive.Close()
	return verifyKeyInArchive(archive.File, "", nil, sinfPath, innerKey), nil
}

// VerifyMainPortableRecipe verifies only the main app executable's recipe from AppleseumManifest.json
// using cached inspection state when available, avoiding decompressing nested extensions/frameworks.
// If no recipe matches the main app bundle prefix, it falls back to the first recipe.
func (d *Details) VerifyMainPortableRecipe(ipaPath string) FairPlayVerifyStatus {
	return d.verifyPortableRecipes(ipaPath, true)
}

// VerifyPortableRecipes verifies every recipe stored in AppleseumManifest.json inside ipaPath.
func (d *Details) VerifyPortableRecipes(ipaPath string) FairPlayVerifyStatus {
	return d.verifyPortableRecipes(ipaPath, false)
}

func (d *Details) verifyPortableRecipes(ipaPath string, mainOnly bool) FairPlayVerifyStatus {
	archive, err := openZipReader(ipaPath)
	if err != nil {
		return FairPlayVerifyUnavailable
	}
	defer archive.Close()

	portableFile := findZipEntry(archive.File, PortableManifestFilename)
	if portableFile == nil {
		return FairPlayVerifyNone
	}
	rawPortable, err := readZipBytes(portableFile, maxPortableManifestBytes)
	if err != nil {
		return FairPlayVerifyUnavailable
	}
	defer clear(rawPortable)
	doc, ok := parseAndValidatePortableManifest(rawPortable)
	if !ok {
		return FairPlayVerifyUnavailable
	}
	defer doc.Clear()

	var cachedPrefix string
	var cachedProbe *machoVerifyProbe
	if d != nil {
		cachedPrefix = d.appPrefix
		cachedProbe = d.mainProbe
	}

	items := doc.Sinfs
	if mainOnly && len(items) > 1 {
		selected := items[0]
		matched := false
		if cachedPrefix != "" {
			for _, item := range items {
				if bundlePrefix, _, ok := splitSinfPath(item.SinfPath); ok && bundlePrefix == cachedPrefix {
					selected = item
					matched = true
					break
				}
			}
		}
		if !matched {
			for _, item := range items {
				if IsMainAppSinfPath(item.SinfPath) {
					selected = item
					break
				}
			}
		}
		items = []PortableSinfRecipe{selected}
	}

	aggregate := FairPlayVerifyNone
	for _, item := range items {
		var key [16]byte
		copy(key[:], item.InnerKey)
		status := verifyKeyInArchive(archive.File, cachedPrefix, cachedProbe, item.SinfPath, key)
		clear(key[:])
		aggregate = combineVerifyStatus(aggregate, status)
		if aggregate == FairPlayVerifyMismatch {
			return FairPlayVerifyMismatch
		}
	}
	return aggregate
}

func combineVerifyStatus(current, next FairPlayVerifyStatus) FairPlayVerifyStatus {
	if next == FairPlayVerifyMismatch || current == FairPlayVerifyMismatch {
		return FairPlayVerifyMismatch
	}
	if next == FairPlayVerifyUnavailable || current == FairPlayVerifyUnavailable {
		return FairPlayVerifyUnavailable
	}
	if next == FairPlayVerifyUnverifiableLegacy || current == FairPlayVerifyUnverifiableLegacy {
		return FairPlayVerifyUnverifiableLegacy
	}
	if next == FairPlayVerifyVerified || current == FairPlayVerifyVerified {
		return FairPlayVerifyVerified
	}
	return current
}

func verifyKeyInArchive(files []*zip.File, cachedPrefix string, cachedProbe *machoVerifyProbe, sinfPath string, innerKey [16]byte) FairPlayVerifyStatus {
	bundlePrefix, stem, ok := splitSinfPath(sinfPath)
	if !ok {
		return FairPlayVerifyUnavailable
	}

	probe := cachedProbe
	if probe == nil || bundlePrefix != cachedPrefix {
		probe = probeBundleExecutable(files, bundlePrefix, stem)
	}
	if probe == nil {
		return FairPlayVerifyUnavailable
	}
	if probe.cryptId == 0 {
		return FairPlayVerifyNone
	}
	if !probe.hasPreEncrypt || len(probe.pages) == 0 {
		return FairPlayVerifyUnverifiableLegacy
	}
	if probe.cdPageSize != fairplay.PageSize {
		return FairPlayVerifyUnavailable
	}

	records := readSupRecordsForProbe(files, bundlePrefix+"SC_Info/"+stem, probe)
	if len(records) < len(probe.pages) {
		return FairPlayVerifyUnavailable
	}

	sliceBasePage := uint32(probe.sliceOffset / fairplay.PageSize)
	for i, sample := range probe.pages {
		absPageIndex := sliceBasePage + sample.pageIndex
		plain, err := fairplay.DecryptPage(innerKey, records[i].Wrapped, records[i].Iv, absPageIndex, sample.raw)
		if err != nil {
			return FairPlayVerifyUnavailable
		}
		sum := hashBytes(probe.preHashAlgo, plain)
		clear(plain)
		if len(sum) < len(sample.preHash) || !bytes.Equal(sum[:len(sample.preHash)], sample.preHash) {
			return FairPlayVerifyMismatch
		}
	}
	return FairPlayVerifyVerified
}

// IsMainAppSinfPath reports whether sinfPath belongs to the top-level Payload/<App>.app/SC_Info/ bundle.
func IsMainAppSinfPath(sinfPath string) bool {
	bundlePrefix, _, ok := splitSinfPath(sinfPath)
	return ok && bundle.MainName(bundlePrefix+"Info.plist") != ""
}

func splitSinfPath(sinfPath string) (bundlePrefix, stem string, ok bool) {
	cleaned := path.Clean(sinfPath)
	idx := strings.LastIndex(cleaned, scInfoDirSegment)
	if idx <= 0 || !strings.HasSuffix(cleaned, uncompressedSinfPathSuffix) {
		return "", "", false
	}
	bundlePrefix = cleaned[:idx+1]
	name := cleaned[idx+len(scInfoDirSegment):]
	stem = strings.TrimSuffix(name, uncompressedSinfPathSuffix)
	if stem == "" || strings.Contains(stem, "/") {
		return "", "", false
	}
	return bundlePrefix, stem, true
}

func probeBundleExecutable(files []*zip.File, bundlePrefix, stem string) *machoVerifyProbe {
	execName := stem
	if infoFile := findZipEntry(files, bundlePrefix+"Info.plist"); infoFile != nil {
		if infoRaw, err := readZipBytes(infoFile, maxMetadataBytes); err == nil {
			if decoded, err := bundle.Decode(infoRaw); err == nil && decoded.Executable != "" {
				execName = decoded.Executable
			}
		}
	}
	execFile := findZipEntry(files, bundlePrefix+execName)
	if execFile == nil {
		return nil
	}
	rc, err := execFile.Open()
	if err != nil {
		return nil
	}
	defer rc.Close()
	probe, err := probeMachoSignature(rc)
	if err != nil {
		return nil
	}
	return probe
}

func readSupRecordsForProbe(files []*zip.File, basePath string, probe *machoVerifyProbe) []fairplay.SupPageRecord {
	count := len(probe.pages)
	for _, ext := range []string{".v5.supf", ".supf"} {
		entry := findZipEntry(files, basePath+ext)
		if entry == nil {
			continue
		}
		rc, err := entry.Open()
		if err != nil {
			continue
		}
		records, err := fairplay.ReadSupfRecords(rc, probe.cpuType, probe.cpuSubType, 0, count)
		rc.Close()
		if err == nil && len(records) == count {
			return records
		}
	}
	absStartPage := int(probe.sliceOffset/fairplay.PageSize) + int(probe.pages[0].pageIndex)
	for _, ext := range []string{".v4.supp", ".supp"} {
		entry := findZipEntry(files, basePath+ext)
		if entry == nil {
			continue
		}
		rc, err := entry.Open()
		if err != nil {
			continue
		}
		records, err := fairplay.ReadSuppRecords(rc, absStartPage, count)
		rc.Close()
		if err == nil && len(records) == count {
			return records
		}
	}
	return nil
}

func findZipEntry(files []*zip.File, name string) *zip.File {
	for _, f := range files {
		if f.Name == name && !f.FileInfo().IsDir() {
			return f
		}
	}
	return nil
}

// ReadPortableManifest reads and validates AppleseumManifest.json from ipaPath.
// Returns os.ErrNotExist wrapped when AppleseumManifest.json is absent.
func ReadPortableManifest(ipaPath string) (PortableManifest, error) {
	archive, err := openZipReader(ipaPath)
	if err != nil {
		return PortableManifest{}, err
	}
	defer archive.Close()

	portableFile := findZipEntry(archive.File, PortableManifestFilename)
	if portableFile == nil {
		return PortableManifest{}, os.ErrNotExist
	}
	rawPortable, err := readZipBytes(portableFile, maxPortableManifestBytes)
	if err != nil {
		return PortableManifest{}, errors.Join(ErrInvalidPortableManifest, err)
	}
	defer clear(rawPortable)
	doc, ok := parseAndValidatePortableManifest(rawPortable)
	if !ok {
		return PortableManifest{}, ErrInvalidPortableManifest
	}
	return doc, nil
}

// EncodePortableManifest validates and serializes FairPlay SINF recipes into AppleseumManifest.json bytes.
func EncodePortableManifest(recipes []PortableSinfRecipe) ([]byte, error) {
	sorted := make([]PortableSinfRecipe, len(recipes))
	for i, item := range recipes {
		sorted[i] = PortableSinfRecipe{
			SinfPath:  item.SinfPath,
			InnerKey:  bytes.Clone(item.InnerKey),
			InnerIviv: bytes.Clone(item.InnerIviv),
			Righ:      bytes.Clone(item.Righ),
		}
	}
	slices.SortFunc(sorted, func(a, b PortableSinfRecipe) int {
		return cmp.Compare(a.SinfPath, b.SinfPath)
	})
	doc := PortableManifest{
		Version: portableManifestVersion,
		Sinfs:   sorted,
	}
	defer doc.Clear()
	raw, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return nil, err
	}
	raw = append(raw, '\n')
	if _, ok := ValidatePortableManifest(raw); !ok {
		clear(raw)
		return nil, errors.New("ipa: invalid portable FairPlay recipes")
	}
	return raw, nil
}
