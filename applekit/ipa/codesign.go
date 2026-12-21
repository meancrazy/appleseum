package ipa

import (
	"bytes"
	"crypto"
	"crypto/x509"
	"encoding/binary"
	"encoding/hex"
	"time"

	"github.com/hyperion-cs/appleseum/applekit/internal/fairplay"
)

const (
	CodeSignAppleAppStore  CodeSignStatus = "apple_app_store"
	CodeSignAppleDeveloper CodeSignStatus = "apple_developer"
	CodeSignSelfSigned     CodeSignStatus = "self_signed"
	CodeSignInvalid        CodeSignStatus = "invalid"
	CodeSignUnsigned       CodeSignStatus = "unsigned"

	CodeSignIntegrityNone               CodeSignIntegrity = ""
	CodeSignIntegrityValid              CodeSignIntegrity = "valid"
	CodeSignIntegrityExecutableMismatch CodeSignIntegrity = "executable_mismatch"
	CodeSignIntegrityMetadataMismatch   CodeSignIntegrity = "metadata_mismatch"
	CodeSignIntegrityMismatch           CodeSignIntegrity = "mismatch"

	CodeSignInstallOk      CodeSignInstallability = "ok"
	CodeSignInstallWarning CodeSignInstallability = "warning"
	CodeSignInstallInvalid CodeSignInstallability = "invalid"
)

const (
	csMagicSuperBlob      = uint32(0xfade0cc0)
	csMagicCodeDir        = uint32(0xfade0c02)
	csMagicCmsWrapper     = uint32(0xfade0b01)
	csSlotCodeDir         = uint32(0)
	csSlotRequirements    = uint32(2)
	csSlotEntitlements    = uint32(5)
	csSlotDerEntitlements = uint32(7)
	csSlotAltCodeDir      = uint32(0x1000)
	csSlotCmsSignature    = uint32(0x10000)
	csVersionTeam         = uint32(0x20200)
	csVersionCodeLimit64  = uint32(0x20300)
	csVersionRuntime      = uint32(0x20500)
	csHashSha1            = uint8(1)
	csHashSha256          = uint8(2)
	csHashSha256Trunc     = uint8(3)
	csHashSha384          = uint8(4)
	csHashSha512          = uint8(5)

	maxSuperBlobSlots   = 64
	maxCodeDirPageShift = 20
	cdHashBytes         = 20
)

// CodeSignStatus classifies the asymmetric signature on the app's main Mach-O.
type CodeSignStatus string

// CodeSignIntegrity reports whether selective executable pages and special slots match CodeDirectory.
type CodeSignIntegrity string

// CodeSignInstallability summarizes whether a package's signature allows direct iOS installation.
type CodeSignInstallability string

// CodeSignDetails summarizes the main executable's code signature and encryption flags.
type CodeSignDetails struct {
	Status                 CodeSignStatus
	Integrity              CodeSignIntegrity
	Signer                 string
	Issuer                 string
	TeamId                 string
	Identifier             string
	CdHash                 string
	HasCodeResources       bool
	HasProvisioningProfile bool
	ProfileType            ProvisioningProfileType
	ProfileDeviceCount     int
	ProfileExpiresAt       string
	ProfileExpired         bool
	CertExpiresAt          string
	CertExpired            bool
	HasPreEncryptHashes    bool
	CryptId                int
}

// Installability classifies whether the signature and provisioning profile allow direct installation.
func (d CodeSignDetails) Installability() CodeSignInstallability {
	if d.Integrity != CodeSignIntegrityNone && d.Integrity != CodeSignIntegrityValid {
		return CodeSignInstallInvalid
	}
	switch d.Status {
	case CodeSignAppleAppStore:
		return CodeSignInstallOk
	case CodeSignAppleDeveloper:
		if !d.HasProvisioningProfile || d.ProfileType == ProfileAppStoreUpload || d.ProfileExpired || d.CertExpired {
			return CodeSignInstallInvalid
		}
		return CodeSignInstallWarning
	default:
		return CodeSignInstallInvalid
	}
}

type parsedCodeDirectory struct {
	raw                 []byte
	identifier          string
	teamId              string
	hashOffset          uint32
	nSpecialSlots       uint32
	nCodeSlots          uint32
	codeLimit           uint64
	hashSize            uint8
	hashType            uint8
	pageSize            uint32
	preEncryptOffset    uint32
	hasPreEncryptHashes bool
}

func applyProfileDetails(details *CodeSignDetails, profile parsedProfile, isAppStoreCert bool, now time.Time) {
	if !profile.present {
		return
	}
	details.HasProvisioningProfile = true
	details.ProfileType = classifyProvisioningProfile(profile, isAppStoreCert)
	details.ProfileDeviceCount = profile.deviceCount
	if !profile.expiresAt.IsZero() {
		exp := profile.expiresAt.UTC()
		details.ProfileExpiresAt = exp.Format(time.RFC3339)
		details.ProfileExpired = exp.Before(now)
	}
}

type superBlobSlots struct {
	primaryCd       []byte
	altCd           []byte
	cms             []byte
	requirements    []byte
	entitlements    []byte
	derEntitlements []byte
}

func parseSuperBlob(blob []byte) (superBlobSlots, bool) {
	if len(blob) < 12 || binary.BigEndian.Uint32(blob[:4]) != csMagicSuperBlob {
		return superBlobSlots{}, false
	}
	totalLen := binary.BigEndian.Uint32(blob[4:8])
	count := binary.BigEndian.Uint32(blob[8:12])
	blobLen := uint64(len(blob))
	if uint64(totalLen) > blobLen || count > maxSuperBlobSlots || 12+uint64(count)*8 > blobLen {
		return superBlobSlots{}, false
	}
	var slots superBlobSlots
	for i := range int(count) {
		entry := blob[12+i*8 : 20+i*8]
		slotType := binary.BigEndian.Uint32(entry[:4])
		slotOffset := binary.BigEndian.Uint32(entry[4:8])
		if uint64(slotOffset)+8 > blobLen {
			return superBlobSlots{}, false
		}
		off := int(slotOffset)
		subMagic := binary.BigEndian.Uint32(blob[off : off+4])
		subLen := binary.BigEndian.Uint32(blob[off+4 : off+8])
		if subLen < 8 || uint64(slotOffset)+uint64(subLen) > blobLen {
			return superBlobSlots{}, false
		}
		sub := blob[off : off+int(subLen)]
		switch {
		case slotType == csSlotCodeDir && subMagic == csMagicCodeDir:
			slots.primaryCd = sub
		case slotType == csSlotAltCodeDir && subMagic == csMagicCodeDir:
			slots.altCd = sub
		case slotType == csSlotCmsSignature && subMagic == csMagicCmsWrapper:
			slots.cms = sub[8:]
		case slotType == csSlotRequirements:
			slots.requirements = sub
		case slotType == csSlotEntitlements:
			slots.entitlements = sub
		case slotType == csSlotDerEntitlements:
			slots.derEntitlements = sub
		}
	}
	return slots, true
}

func verifyCodeSignatureBlob(blob []byte, roots *x509.CertPool, hasCodeResources bool, profile parsedProfile, layout machoLayout, sliceOffset uint64, sampled map[uint32][]byte, infoPlistRaw, codeResourcesRaw []byte, now time.Time) (CodeSignDetails, *machoVerifyProbe) {
	details := CodeSignDetails{
		Status:                 CodeSignInvalid,
		HasCodeResources:       hasCodeResources,
		HasProvisioningProfile: profile.present,
		CryptId:                layout.cryptId,
	}
	applyProfileDetails(&details, profile, false, now)
	slots, ok := parseSuperBlob(blob)
	if !ok || len(slots.primaryCd) == 0 {
		return details, nil
	}
	parsedPrimary, ok := parseCodeDirectory(slots.primaryCd)
	if !ok {
		return details, nil
	}
	details.Identifier = parsedPrimary.identifier
	details.TeamId = parsedPrimary.teamId
	details.CdHash = computeCdHash(parsedPrimary)
	details.HasPreEncryptHashes = parsedPrimary.hasPreEncryptHashes

	integrityCd := parsedPrimary
	preCd := parsedPrimary

	if len(slots.cms) == 0 {
		details.Status = CodeSignSelfSigned
	} else {
		cmsInfo, err := verifyCmsSignature(slots.cms, slots.primaryCd, slots.altCd, roots)
		details.Signer = cmsInfo.signer
		details.Issuer = cmsInfo.issuer
		if !cmsInfo.leafNotAfter.IsZero() {
			exp := cmsInfo.leafNotAfter.UTC()
			details.CertExpiresAt = exp.Format(time.RFC3339)
			details.CertExpired = exp.Before(now)
		}
		if err != nil {
			details.Status = CodeSignInvalid
			return details, buildVerifyProbe(layout, sliceOffset, preCd, sampled)
		}
		if cmsInfo.altCdVerified {
			if parsedAlt, ok := parseCodeDirectory(slots.altCd); ok {
				integrityCd = parsedAlt
				details.CdHash = computeCdHash(parsedAlt)
				if details.Identifier == "" {
					details.Identifier = parsedAlt.identifier
				}
				if details.TeamId == "" {
					details.TeamId = parsedAlt.teamId
				}
				if parsedAlt.hasPreEncryptHashes {
					details.HasPreEncryptHashes = true
					preCd = parsedAlt
				}
			}
		}
		appStoreLeaf := isAppStoreLeaf(cmsInfo.leaf)
		if !cmsInfo.appleTrusted {
			details.Status = CodeSignSelfSigned
		} else if appStoreLeaf && !profile.present {
			details.Status = CodeSignAppleAppStore
		} else {
			details.Status = CodeSignAppleDeveloper
		}
		applyProfileDetails(&details, profile, cmsInfo.appleTrusted && appStoreLeaf, now)
	}

	probe := buildVerifyProbe(layout, sliceOffset, preCd, sampled)
	details.Integrity = verifyCodeDirectoryIntegrity(integrityCd, layout, sampled, map[uint32][]byte{
		1: infoPlistRaw,
		2: slots.requirements,
		3: codeResourcesRaw,
		5: slots.entitlements,
		7: slots.derEntitlements,
	})
	return details, probe
}

func buildVerifyProbe(layout machoLayout, sliceOffset uint64, cd parsedCodeDirectory, sampled map[uint32][]byte) *machoVerifyProbe {
	probe := &machoVerifyProbe{
		cpuType:     layout.cpuType,
		cpuSubType:  layout.cpuSubType,
		sliceOffset: sliceOffset,
		cryptOff:    layout.cryptOff,
		cryptSize:   layout.cryptSize,
		cryptId:     layout.cryptId,
		cdPageSize:  cd.pageSize,
	}
	algo, hasAlgo := hashAlgoForCdType(cd.hashType)
	if !cd.hasPreEncryptHashes || !hasAlgo || cd.hashSize == 0 || layout.cryptId == 0 ||
		layout.cryptOff == 0 || layout.cryptOff%fairplay.PageSize != 0 || layout.cryptSize < fairplay.PageSize {
		return probe
	}
	startPage := layout.cryptOff / fairplay.PageSize
	count := uint32(1)
	if layout.cryptSize >= 2*fairplay.PageSize {
		count = 2
	}
	cdRawLen := uint64(len(cd.raw))
	for i := range count {
		pageIdx := startPage + i
		if pageIdx >= cd.nCodeSlots {
			break
		}
		raw := sampled[pageIdx]
		if len(raw) != fairplay.PageSize {
			continue
		}
		off64 := uint64(cd.preEncryptOffset) + uint64(pageIdx)*uint64(cd.hashSize)
		if off64 > cdRawLen || uint64(cd.hashSize) > cdRawLen-off64 {
			break
		}
		off := int(off64)
		probe.pages = append(probe.pages, machoPageSample{
			pageIndex: pageIdx,
			raw:       raw,
			preHash:   bytes.Clone(cd.raw[off : off+int(cd.hashSize)]),
		})
	}
	if len(probe.pages) > 0 {
		probe.hasPreEncrypt = true
		probe.preHashAlgo = algo
	}
	return probe
}

func verifyCodeDirectoryIntegrity(cd parsedCodeDirectory, layout machoLayout, sampled map[uint32][]byte, specialInputs map[uint32][]byte) CodeSignIntegrity {
	algo, hasAlgo := hashAlgoForCdType(cd.hashType)
	if !hasAlgo || cd.hashSize == 0 {
		return CodeSignIntegrityNone
	}
	if cd.nCodeSlots > 0 && cd.pageSize != fairplay.PageSize && cd.pageSize != 0 {
		// Unsampled page sizes (e.g. 16 KiB) cannot be matched against 4 KiB captures.
		metaOnly := verifySpecialSlotHashes(cd, algo, specialInputs)
		if metaOnly {
			return CodeSignIntegrityMetadataMismatch
		}
		return CodeSignIntegrityNone
	}

	execMismatch := false
	cdRawLen := uint64(len(cd.raw))
	if cd.codeLimit > layout.sigOffset || (cd.nCodeSlots > 0 && (cd.codeLimit == 0 || cd.pageSize == 0 || len(sampled) == 0)) {
		execMismatch = true
	} else if cd.nCodeSlots > 0 {
		for idx, raw := range sampled {
			pageStart := uint64(idx) * uint64(cd.pageSize)
			if pageStart >= cd.codeLimit {
				continue
			}
			if idx >= cd.nCodeSlots {
				execMismatch = true
				break
			}
			chunkLen := min(uint64(len(raw)), cd.codeLimit-pageStart)
			off64 := uint64(cd.hashOffset) + uint64(idx)*uint64(cd.hashSize)
			if off64 > cdRawLen || uint64(cd.hashSize) > cdRawLen-off64 {
				execMismatch = true
				break
			}
			off := int(off64)
			sum := hashBytes(algo, raw[:int(chunkLen)])
			if len(sum) < int(cd.hashSize) || !bytes.Equal(sum[:cd.hashSize], cd.raw[off:off+int(cd.hashSize)]) {
				execMismatch = true
				break
			}
		}
	}

	metaMismatch := verifySpecialSlotHashes(cd, algo, specialInputs)

	switch {
	case execMismatch && metaMismatch:
		return CodeSignIntegrityMismatch
	case execMismatch:
		return CodeSignIntegrityExecutableMismatch
	case metaMismatch:
		return CodeSignIntegrityMetadataMismatch
	default:
		return CodeSignIntegrityValid
	}
}

func verifySpecialSlotHashes(cd parsedCodeDirectory, algo crypto.Hash, specialInputs map[uint32][]byte) bool {
	cdRawLen := uint64(len(cd.raw))
	for slot, data := range specialInputs {
		if slot == 0 || slot > cd.nSpecialSlots {
			continue
		}
		specialOff := uint64(slot) * uint64(cd.hashSize)
		if specialOff > uint64(cd.hashOffset) {
			return true
		}
		off64 := uint64(cd.hashOffset) - specialOff
		if uint64(cd.hashSize) > cdRawLen-off64 {
			return true
		}
		off := int(off64)
		want := cd.raw[off : off+int(cd.hashSize)]
		if isAllZero(want) {
			continue
		}
		if len(data) == 0 {
			return true
		}
		sum := hashBytes(algo, data)
		if len(sum) < int(cd.hashSize) || !bytes.Equal(sum[:cd.hashSize], want) {
			return true
		}
	}
	return false
}

func parseCodeDirectory(cd []byte) (parsedCodeDirectory, bool) {
	var out parsedCodeDirectory
	if len(cd) < 44 || binary.BigEndian.Uint32(cd[:4]) != csMagicCodeDir {
		return out, false
	}
	out.raw = cd
	version := binary.BigEndian.Uint32(cd[8:12])
	out.hashOffset = binary.BigEndian.Uint32(cd[16:20])
	identOffset := binary.BigEndian.Uint32(cd[20:24])
	out.nSpecialSlots = binary.BigEndian.Uint32(cd[24:28])
	out.nCodeSlots = binary.BigEndian.Uint32(cd[28:32])
	out.codeLimit = uint64(binary.BigEndian.Uint32(cd[32:36]))
	out.hashSize = cd[36]
	out.hashType = cd[37]
	if shift := cd[39]; shift >= 1 && shift <= maxCodeDirPageShift {
		out.pageSize = uint32(1) << shift
	}
	if version >= csVersionCodeLimit64 && len(cd) >= 64 {
		if cl64 := binary.BigEndian.Uint64(cd[56:64]); cl64 != 0 {
			out.codeLimit = cl64
		}
	}
	out.identifier = readNulString(cd, identOffset)
	if version >= csVersionTeam && len(cd) >= 52 {
		if teamOffset := binary.BigEndian.Uint32(cd[48:52]); teamOffset != 0 {
			out.teamId = readNulString(cd, teamOffset)
		}
	}
	if version >= csVersionRuntime && len(cd) >= 96 {
		preOffset := binary.BigEndian.Uint32(cd[92:96])
		if preOffset != 0 && out.hashSize > 0 {
			preSize := uint64(out.nCodeSlots) * uint64(out.hashSize)
			specialSize := uint64(out.nSpecialSlots) * uint64(out.hashSize)
			if specialSize <= uint64(out.hashOffset) && uint64(preOffset)+preSize <= uint64(out.hashOffset)-specialSize {
				out.preEncryptOffset = preOffset
				out.hasPreEncryptHashes = true
			}
		}
	}
	return out, true
}

func hashAlgoForCdType(hashType uint8) (crypto.Hash, bool) {
	switch hashType {
	case csHashSha1:
		return crypto.SHA1, true
	case csHashSha256, csHashSha256Trunc:
		return crypto.SHA256, true
	case csHashSha384:
		return crypto.SHA384, true
	case csHashSha512:
		return crypto.SHA512, true
	default:
		return 0, false
	}
}

func computeCdHash(cd parsedCodeDirectory) string {
	algo, ok := hashAlgoForCdType(cd.hashType)
	if !ok {
		algo = crypto.SHA256
	}
	sum := hashBytes(algo, cd.raw)
	return hex.EncodeToString(sum[:min(len(sum), cdHashBytes)])
}
