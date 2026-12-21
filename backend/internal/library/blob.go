package library

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"

	"github.com/hyperion-cs/appleseum/applekit/ipa"
)

const (
	hashBufferBytes = 65_536
)

// PortableInspector inspects an IPA and reports whether it is a trusted portable blob.
type PortableInspector func(string) (ipa.Details, bool, error)

// HashFile computes the lowercase SHA-256 hex digest and byte size of path.
func HashFile(path string) (string, int64, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer file.Close()

	hasher := sha256.New()
	buf := make([]byte, hashBufferBytes)
	size, err := io.CopyBuffer(hasher, file, buf)
	if err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(hasher.Sum(nil)), size, nil
}

// IsTrustedPortable reports whether an already-inspected IPA is a clean, normalized,
// Apple App Store-signed portable package safe to share across accounts as cache.
func IsTrustedPortable(inspected ipa.Details, verify ipa.FairPlayVerifyStatus) bool {
	if inspected.CodeSign.Status != ipa.CodeSignAppleAppStore || inspected.CodeSign.HasProvisioningProfile {
		return false
	}
	if inspected.CodeSign.Integrity != "" && inspected.CodeSign.Integrity != ipa.CodeSignIntegrityValid {
		return false
	}
	if inspected.CodeSign.CdHash == "" || inspected.Privacy != ipa.FilePrivacyClean || inspected.NeedsZipNormalization {
		return false
	}
	if inspected.PortableManifest == ipa.PortableInvalid {
		return false
	}
	if inspected.CodeSign.CryptId == 0 {
		return true
	}
	return inspected.PortableManifest == ipa.PortableValid && verify == ipa.FairPlayVerifyVerified
}

func inspectTrustedPortable(path string, mainOnly bool) (ipa.Details, ipa.FairPlayVerifyStatus, bool, error) {
	inspected, err := ipa.InspectDetails(path)
	if err != nil {
		return ipa.Details{}, ipa.FairPlayVerifyNone, false, err
	}
	verify := ipa.FairPlayVerifyNone
	if inspected.CodeSign.CryptId != 0 && inspected.PortableManifest == ipa.PortableValid {
		if mainOnly {
			verify = inspected.VerifyMainPortableRecipe(path)
		} else {
			verify = inspected.VerifyPortableRecipes(path)
		}
	}
	return inspected, verify, IsTrustedPortable(inspected, verify), nil
}
