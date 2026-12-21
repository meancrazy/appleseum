package ipa

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestRefreshExpiryUpdatesFlags(t *testing.T) {
	now := time.Date(2_026, 12, 21, 12, 0, 0, 0, time.UTC)
	d := Details{
		CodeSign: CodeSignDetails{
			CertExpiresAt:    now.Add(-time.Hour).Format(time.RFC3339),
			CertExpired:      false,
			ProfileExpiresAt: now.Add(time.Hour).Format(time.RFC3339),
			ProfileExpired:   true,
		},
	}
	d.RefreshExpiry(now)
	if !d.CodeSign.CertExpired {
		t.Fatal("expected CertExpired=true for past cert expiry")
	}
	if d.CodeSign.ProfileExpired {
		t.Fatal("expected ProfileExpired=false for future profile expiry")
	}
}

func TestRepackIpaWithHashMatchesOutputFile(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src.ipa")
	dst := filepath.Join(dir, "dst.ipa")
	macho := testThinMacho(0, testCodeDirectory("com.example.hash", "TEAM", false), nil)
	writeFixtureZip(t, src, map[string][]byte{
		"Payload/App.app/Info.plist": []byte(`<plist><dict><key>CFBundleIdentifier</key><string>com.example.hash</string><key>CFBundleVersion</key><string>1</string><key>CFBundleExecutable</key><string>App</string></dict></plist>`),
		"Payload/App.app/App":        macho,
		"iTunesMetadata.plist":       []byte(`<plist><dict><key>appleId</key><string>user@example.com</string><key>itemName</key><string>App</string></dict></plist>`),
	})

	res, err := RepackIpaWithHash(context.Background(), src, dst, RepackOptions{
		CleanMetadata: true,
		NormalizeZip:  true,
	})
	if err != nil {
		t.Fatalf("RepackIpaWithHash: %v", err)
	}
	if !res.Changed {
		t.Fatal("expected Changed=true")
	}
	raw, err := os.ReadFile(dst)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(raw)
	wantSha := hex.EncodeToString(sum[:])
	if res.Sha256 != wantSha || res.Size != int64(len(raw)) {
		t.Fatalf("got (sha=%s, size=%d), want (sha=%s, size=%d)", res.Sha256, res.Size, wantSha, len(raw))
	}
}

func TestIsTailZipEntryAndVerifyMainPortableRecipe(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "main.ipa")
	info := []byte(`<plist><dict><key>CFBundleIdentifier</key><string>com.example.main</string><key>CFBundleVersion</key><string>1</string><key>CFBundleExecutable</key><string>Main</string></dict></plist>`)
	macho := testThinMacho(0, testCodeDirectory("com.example.main", "TEAM", false), nil)
	badManifest, err := EncodePortableManifest([]PortableSinfRecipe{
		{
			SinfPath:  "Payload/Main.app/SC_Info/Main.sinf",
			InnerKey:  bytes.Repeat([]byte{1}, 16),
			InnerIviv: bytes.Repeat([]byte{2}, 16),
			Righ:      bytes.Repeat([]byte{3}, 64),
		},
		{
			SinfPath:  "Payload/Main.app/Frameworks/Extra.framework/SC_Info/Extra.sinf",
			InnerKey:  bytes.Repeat([]byte{4}, 16),
			InnerIviv: bytes.Repeat([]byte{5}, 16),
			Righ:      bytes.Repeat([]byte{6}, 64),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	writeFixtureZip(t, p, map[string][]byte{
		"Payload/Main.app/Info.plist": info,
		"Payload/Main.app/Main":       macho,
		PortableManifestFilename:      badManifest,
	})
	// VerifyMainPortableRecipe must handle unencrypted main app without error (returns None).
	details, err := InspectDetails(p)
	if err != nil {
		t.Fatal(err)
	}
	if status := details.VerifyMainPortableRecipe(p); status != FairPlayVerifyNone {
		t.Fatalf("VerifyMainPortableRecipe status = %q, want %q", status, FairPlayVerifyNone)
	}
	// A zero Details (as returned after SQLite cache round-trip with empty appPrefix)
	// must still select the main app recipe via IsMainAppSinfPath rather than the first extension.
	var zeroDetails Details
	if status := zeroDetails.VerifyMainPortableRecipe(p); status != FairPlayVerifyNone {
		t.Fatalf("zero Details VerifyMainPortableRecipe status = %q, want %q", status, FairPlayVerifyNone)
	}
	if status := details.VerifyPortableRecipes(p); status != FairPlayVerifyUnavailable {
		t.Fatalf("VerifyPortableRecipes status = %q, want %q (missing framework)", status, FairPlayVerifyUnavailable)
	}
	atTail, err := isTailZipEntry(p, PortableManifestFilename)
	if err != nil {
		t.Fatalf("isTailZipEntry: %v", err)
	}
	// writeFixtureZip sorts keys or iterates map; ensure details.PortableManifestAtTail agrees with isTailZipEntry.
	if details.PortableManifestAtTail != atTail {
		t.Fatalf("PortableManifestAtTail=%v != isTailZipEntry=%v", details.PortableManifestAtTail, atTail)
	}
}

func TestIsMainAppSinfPath(t *testing.T) {
	cases := []struct {
		path string
		want bool
	}{
		{"Payload/App.app/SC_Info/App.sinf", true},
		{"Payload/My App.app/SC_Info/MainExec.sinf", true},
		{"Payload/App.app/PlugIns/Widget.appex/SC_Info/Widget.sinf", false},
		{"Payload/App.app/Frameworks/Lib.framework/SC_Info/Lib.sinf", false},
		{"Payload/App.app/Watch/WatchApp.app/SC_Info/WatchApp.sinf", false},
		{"Payload/App.app/AppClips/Clip.app/SC_Info/Clip.sinf", false},
		{"SC_Info/App.sinf", false},
		{"Payload/App.app/App.plist", false},
	}
	for _, tc := range cases {
		if got := IsMainAppSinfPath(tc.path); got != tc.want {
			t.Errorf("IsMainAppSinfPath(%q) = %v, want %v", tc.path, got, tc.want)
		}
	}
}

func TestDetailsCloneDeepCopiesSlicesAndClearsProbe(t *testing.T) {
	itemMatch := true
	vendorMatch := false
	orig := Details{
		Platforms:         []string{"iPhoneOS"},
		ManifestSinfPaths: []string{"Payload/App.app/SC_Info/App.sinf"},
		Sinfs: []SinfDetails{{
			Path:        "Payload/App.app/SC_Info/App.sinf",
			Righ:        []SinfRightField{{Tag: "veID", ValueDec: 1}},
			ItemMatch:   &itemMatch,
			VendorMatch: &vendorMatch,
			Raw:         []byte{1, 2, 3},
		}},
		appPrefix: "Payload/App.app/",
		mainProbe: &machoVerifyProbe{cryptId: 1},
	}

	cloned := orig.Clone()
	if cloned.appPrefix != "" || cloned.mainProbe != nil {
		t.Fatalf("expected clone to clear unexported probe state, got prefix=%q probe=%v", cloned.appPrefix, cloned.mainProbe)
	}
	cloned.Platforms[0] = "WatchOS"
	cloned.ManifestSinfPaths[0] = "changed"
	cloned.Sinfs[0].Righ[0].ValueDec = 99
	cloned.Sinfs[0].Raw[0] = 9
	*cloned.Sinfs[0].ItemMatch = false
	*cloned.Sinfs[0].VendorMatch = true

	if orig.Platforms[0] != "iPhoneOS" || orig.ManifestSinfPaths[0] != "Payload/App.app/SC_Info/App.sinf" ||
		orig.Sinfs[0].Righ[0].ValueDec != 1 || orig.Sinfs[0].Raw[0] != 1 || !*orig.Sinfs[0].ItemMatch || *orig.Sinfs[0].VendorMatch {
		t.Fatalf("mutating clone affected original: %+v", orig)
	}
}
