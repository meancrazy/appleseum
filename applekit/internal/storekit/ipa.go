package storekit

import (
	"archive/zip"
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"maps"
	"os"
	"path/filepath"
	"time"

	"github.com/hyperion-cs/appleseum/applekit/internal/bundle"
	"github.com/hyperion-cs/appleseum/applekit/internal/zipnorm"
	"howett.net/plist"
)

const (
	maxIpaMetadata         = 8_388_608
	downloadCopyBufferSize = 65_536
)

// assembleIpa writes the downloaded archive to dstPath with the item's metadata and
// licenses added; every other entry is copied without recompression.
func assembleIpa(ctx context.Context, srcPath, dstPath string, item map[string]any) error {
	return assembleIpaWithOptions(ctx, srcPath, dstPath, item, DownloadOptions{}, false)
}

func assembleIpaWithOptions(ctx context.Context, srcPath, dstPath string, item map[string]any, options DownloadOptions, md5Verified bool) (err error) {
	if err := ctx.Err(); err != nil {
		return err
	}
	zr, err := zip.OpenReader(srcPath)
	if err != nil {
		return fmt.Errorf("open downloaded ipa: %w", err)
	}
	defer zr.Close()
	bundleName, bundleExec, sinfPaths, err := probeBundle(&zr.Reader)
	if err != nil {
		return err
	}
	meta, err := buildMetadata(item)
	if err != nil {
		return err
	}
	type addition struct {
		name   string
		body   []byte
		method uint16
	}
	additions := []addition{{name: "iTunesMetadata.plist", body: meta, method: zip.Deflate}}
	sinfs := extractSinfs(item)
	var sinfAdditions []addition
	if len(sinfs) > 0 {
		if len(sinfPaths) == 0 && bundleExec != "" {
			sinfPaths = []string{"SC_Info/" + bundleExec + ".sinf"}
		}
		if len(sinfPaths) == 0 {
			return fmt.Errorf("IPA has no license destinations")
		}
		for i := range min(len(sinfs), len(sinfPaths)) {
			sinfAdditions = append(sinfAdditions, addition{
				name:   "Payload/" + bundleName + ".app/" + sinfPaths[i],
				body:   sinfs[i],
				method: zip.Deflate,
			})
		}
	}
	replacements := map[string]bool{
		"iTunesMetadata.plist":          true,
		bundle.PortableManifestFilename: true,
	}
	for _, entry := range sinfAdditions {
		replacements[entry.name] = true
	}
	portableAdded := false
	if len(sinfAdditions) > 0 && options.PrepareSinfs != nil {
		entries := make([]SinfEntry, len(sinfAdditions))
		for i, entry := range sinfAdditions {
			entries[i] = SinfEntry{Path: entry.name, Raw: entry.body}
		}
		if manifestBody, prepErr := options.PrepareSinfs(ctx, srcPath, entries); prepErr == nil && len(manifestBody) > 0 {
			defer clear(manifestBody)
			// Place AppleseumManifest.json last so overlays can strip only the ZIP tail.
			additions = append(additions, addition{name: bundle.PortableManifestFilename, body: manifestBody, method: zip.Store})
			portableAdded = true
		}
	}
	if !portableAdded {
		additions = append(additions, sinfAdditions...)
	}
	out, err := os.CreateTemp(filepath.Dir(dstPath), ".ipa-*")
	if err != nil {
		return err
	}
	defer func() {
		if closeErr := out.Close(); closeErr != nil && !errors.Is(closeErr, os.ErrClosed) {
			err = errors.Join(err, closeErr)
		}
		err = removeDownloadFile(out.Name(), err)
	}()
	bw := bufio.NewWriterSize(out, downloadWriteBuffer)
	var hasher hash.Hash
	var writerTarget io.Writer = bw
	if options.OnAssembled != nil {
		hasher = sha256.New()
		writerTarget = io.MultiWriter(bw, hasher)
	}
	dw := &downloadWriter{writer: writerTarget, options: options}
	zw := zip.NewWriter(dw)
	defer zw.Close()
	buffer := make([]byte, downloadCopyBufferSize)
	if md5Verified {
		if err := zipnorm.CopyRawEntries(ctx, &zr.Reader, zw, replacements, buffer); err != nil {
			return err
		}
	} else {
		if err := zipnorm.ReuseEntries(ctx, &zr.Reader, zw, replacements, buffer); err != nil {
			return err
		}
	}
	// Replace old entries; append metadata before licenses or portable manifest.
	for _, entry := range additions {
		if err := addZipFile(zw, entry.name, entry.body, entry.method); err != nil {
			return err
		}
	}
	if err := zw.Close(); err != nil {
		return fmt.Errorf("finalize ipa: %w", err)
	}
	if err := bw.Flush(); err != nil {
		return fmt.Errorf("flush ipa: %w", err)
	}
	if err := out.Close(); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := zr.Close(); err != nil {
		return err
	}
	if err := os.Rename(out.Name(), dstPath); err != nil {
		return err
	}
	if options.OnAssembled != nil {
		options.OnAssembled(hex.EncodeToString(hasher.Sum(nil)), dw.written)
	}
	return nil
}

func probeBundle(zr *zip.Reader) (bundleName, bundleExec string, sinfPaths []string, err error) {
	// A direct child of Payload is the main app. Nested apps can appear first.
	for _, file := range zr.File {
		name := bundle.MainName(file.Name)
		if name == "" {
			continue
		}
		bundleName = name
		data, err := readZip(file)
		if err != nil {
			return "", "", nil, err
		}
		info, err := bundle.Decode(data)
		if err != nil {
			return "", "", nil, err
		}
		bundleExec = info.Executable
		break
	}
	if bundleName == "" {
		return "", "", nil, fmt.Errorf("IPA has no top-level app bundle")
	}
	manifest := "Payload/" + bundleName + ".app/SC_Info/Manifest.plist"
	for _, file := range zr.File {
		if file.Name != manifest {
			continue
		}
		data, err := readZip(file)
		if err != nil {
			return "", "", nil, err
		}
		var info struct {
			Paths []string `plist:"SinfPaths"`
		}
		if err := decodePlist(data, &info); err != nil {
			return "", "", nil, err
		}
		sinfPaths = info.Paths
		break
	}
	return
}

func extractSinfs(item map[string]any) [][]byte {
	arr, _ := item["sinfs"].([]any)
	var out [][]byte
	for _, v := range arr {
		m, _ := v.(map[string]any)
		if m == nil {
			continue
		}
		if sinf, ok := m["sinf"].([]byte); ok && len(sinf) > 0 {
			out = append(out, sinf)
		}
	}
	return out
}

func buildMetadata(item map[string]any) ([]byte, error) {
	source, _ := item["metadata"].(map[string]any)
	meta := maps.Clone(source)
	if meta == nil {
		meta = map[string]any{}
	}
	for _, key := range bundle.AccountMetadataKeys {
		delete(meta, key)
	}
	meta["is-purchased-redownload"] = true

	b, err := plist.Marshal(meta, plist.XMLFormat)
	if err != nil {
		return nil, fmt.Errorf("encode iTunesMetadata: %w", err)
	}
	return b, nil
}

func readZip(f *zip.File) ([]byte, error) {
	if f.UncompressedSize64 > maxIpaMetadata {
		return nil, fmt.Errorf("IPA metadata exceeds %d bytes", maxIpaMetadata)
	}
	rc, err := f.Open()
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	data, err := io.ReadAll(io.LimitReader(rc, maxIpaMetadata+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxIpaMetadata {
		return nil, fmt.Errorf("IPA metadata exceeds %d bytes", maxIpaMetadata)
	}
	return data, nil
}

func addZipFile(zw *zip.Writer, name string, data []byte, method uint16) error {
	return zipnorm.WriteFile(zw, name, data, method, time.Time{})
}

type contextReader struct {
	ctx    context.Context
	reader io.Reader
}

func (r contextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.reader.Read(p)
}
