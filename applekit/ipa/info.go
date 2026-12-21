// Package ipa reads app metadata and artwork from IPA archives.
package ipa

import (
	"archive/zip"
	"fmt"
	"strings"

	"github.com/hyperion-cs/appleseum/applekit/artwork"
	"github.com/hyperion-cs/appleseum/applekit/internal/bundle"
	"howett.net/plist"
)

const (
	maxMetadataBytes = 1_048_576
)

// Metadata describes the main app bundle in an IPA.
type Metadata struct {
	Bundle string
	// Version is CFBundleVersion, used in installation manifests.
	Version string
	Name    string
	// DisplayVersion is CFBundleShortVersionString, falling back to Version.
	DisplayVersion string
	MinimumOs      string
	VersionId      string
	ReleasedAt     string
}

// Inspect reads the main app metadata without contacting Apple.
func Inspect(path string) (Metadata, error) {
	archive, err := openZipReader(path)
	if err != nil {
		return Metadata{}, err
	}
	defer archive.Close()
	var meta Metadata
	var found bool
	var itunesFile *zip.File
	for _, file := range archive.File {
		switch {
		case !found && bundle.MainName(file.Name) != "":
			body, err := readZipBytes(file, maxMetadataBytes)
			if err != nil {
				return Metadata{}, err
			}
			info, err := bundle.Decode(body)
			if err != nil {
				return Metadata{}, err
			}
			if info.Bundle == "" || info.Version == "" {
				return Metadata{}, fmt.Errorf("missing bundle identifier or version")
			}
			appPrefix := strings.TrimSuffix(file.Name, "Info.plist")
			meta = Metadata{
				Bundle:         info.Bundle,
				Version:        info.Version,
				Name:           info.Name,
				DisplayVersion: info.DisplayVersion,
				MinimumOs:      info.MinimumOs,
				ReleasedAt:     bundle.ReleaseTime(archive.File, appPrefix, info.Executable),
			}
			found = true
		case file.Name == "iTunesMetadata.plist":
			itunesFile = file
		}
	}
	if !found {
		return Metadata{}, fmt.Errorf("app Info.plist not found")
	}
	if itunesFile != nil {
		if rawMeta, err := readZipBytes(itunesFile, maxMetadataBytes); err == nil {
			metaInfo := inspectItunesMetadata(rawMeta)
			meta.VersionId = metaInfo.versionId
			if metaInfo.itemName != "" {
				meta.Name = metaInfo.itemName
			}
		}
	}
	return meta, nil
}

// Artwork returns decodable artwork bytes from an IPA, without UI resizing.
func Artwork(path string) ([]byte, error) {
	archive, err := openZipReader(path)
	if err != nil {
		return nil, err
	}
	defer archive.Close()

	read := func(file *zip.File) ([]byte, error) {
		return readZipBytes(file, artwork.MaxBytes)
	}

	for _, file := range archive.File {
		if file.Name == "iTunesArtwork" || file.Name == "iTunesArtwork@2x" {
			if raw, err := read(file); err == nil {
				if _, err := artwork.Decode(raw); err == nil {
					return raw, nil
				}
			}
		}
	}
	var prefix string
	var names []string
	for _, file := range archive.File {
		if bundle.MainName(file.Name) != "" {
			prefix = strings.TrimSuffix(file.Name, "Info.plist")
			var info struct {
				Files []string `plist:"CFBundleIconFiles"`
				File  string   `plist:"CFBundleIconFile"`
				Icons struct {
					Primary struct {
						Files []string `plist:"CFBundleIconFiles"`
					} `plist:"CFBundlePrimaryIcon"`
				} `plist:"CFBundleIcons"`
			}
			raw, err := read(file)
			if err == nil {
				plist.Unmarshal(raw, &info)
			}
			names = append(names, info.Icons.Primary.Files...)
			names = append(names, info.Files...)
			if info.File != "" {
				names = append(names, info.File)
			}
			break
		}
	}
	var best []byte
	bestSize := 0
	for _, file := range archive.File {
		if prefix == "" || !strings.HasPrefix(file.Name, prefix) {
			continue
		}
		base := strings.TrimPrefix(file.Name, prefix)
		if strings.Contains(base, "/") || !strings.HasSuffix(strings.ToLower(base), ".png") {
			continue
		}
		match := strings.HasPrefix(base, "AppIcon")
		for _, name := range names {
			name = strings.TrimSuffix(name, ".png")
			if base == name+".png" || strings.HasPrefix(base, name+"@") || strings.HasPrefix(base, name+"~") {
				match = true
			}
		}
		if !match {
			continue
		}
		raw, err := read(file)
		if err != nil {
			continue
		}
		icon, err := artwork.Decode(raw)
		if err == nil {
			size := icon.Bounds().Dx() * icon.Bounds().Dy()
			if size > bestSize {
				best, bestSize = raw, size
			}
		}
	}
	if best == nil {
		return nil, fmt.Errorf("app icon not found")
	}
	return best, nil
}
