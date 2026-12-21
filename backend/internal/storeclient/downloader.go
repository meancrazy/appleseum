package storeclient

import (
	"bufio"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"github.com/hyperion-cs/appleseum/applekit"
	"github.com/hyperion-cs/appleseum/applekit/ipa"

	"appleseum/backend/internal/db"
	"appleseum/backend/internal/fault"
	"appleseum/backend/internal/library"
	"appleseum/backend/internal/rawlog"
	"appleseum/backend/internal/wire"
)

const (
	downloadTimeout       = 30 * time.Minute
	downloadIdleTimeout   = 2 * time.Minute
	progressInterval      = 250 * time.Millisecond
	spaceCheckInterval    = 5 * time.Second
	storageRetryDelay     = 5 * time.Second
	downloadCopyBufferLen = 65_536
	downloadWriteBufLen   = 524_288
)

func (s *Service) work() {
	for {
		for s.downloadNext() {
		}
		select {
		case <-s.ctx.Done():
			return
		case <-s.wake:
		}
	}
}

func (s *Service) downloadNext() bool {
	if s.ctx.Err() != nil {
		return false
	}
	queued, err := s.db.HasQueuedStoreDownloads(s.ctx)
	if err != nil || !queued {
		s.lib.StorageFailure(err)
		s.report("store_download_queue", err)
		return false
	}
	if err := s.lib.WaitStorage(s.ctx); err != nil {
		return false
	}
	job, claimed, err := s.db.ClaimStoreDownload(s.ctx)
	if err != nil || !claimed {
		s.lib.StorageFailure(err)
		s.report("store_download_claim", err)
		return false
	}
	select {
	case s.wake <- struct{}{}:
	default:
	}

	defer rawlog.Begin("store download")()
	ctx, cancel := context.WithTimeout(s.ctx, downloadTimeout)
	defer cancel()
	defer s.lib.Track(job.Id, cancel)()

	partial := filepath.Join(s.db.Directory(), "packages", job.Id+".partial")
	defer s.lib.RemoveTemporary(partial)

	finish := func(status wire.DownloadStatus, code fault.Code) bool {
		rawlog.Log("store download status=%s code=%s", status, cmp.Or(code, "none"))
		s.lib.RemoveTemporary(partial)
		err := s.db.FinishDownload(context.WithoutCancel(ctx), job.Id, status, code)
		s.lib.StorageFailure(err)
		s.report("store_download_complete", err)
		return err == nil
	}

	if canceling, e := s.db.Canceling(ctx, job.Id); e != nil || canceling {
		if e != nil {
			s.lib.StorageFailure(e)
			return finish(wire.Failed, fault.Of(e))
		}
		return finish(wire.Canceled, "")
	}

	release, err := s.lib.DownloadSlot(ctx, job.Owner)
	if err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return finish(wire.Failed, fault.DownloadTimeout)
		}
		if ctx.Err() != nil {
			return finish(wire.Canceled, "")
		}
		return finish(wire.Failed, fault.Of(err))
	}
	defer release()

	publishScope := db.Scope{Owner: job.Owner, Public: s.public, SharedLibrary: s.sharedLibrary}
	if handled, ok := s.tryCacheHit(ctx, publishScope, job, finish); handled {
		return ok
	}

	unreserve, err := s.lib.ReserveDownload(job.Total)
	if err != nil {
		if fault.Is(err, fault.StorageFull) {
			_ = s.db.RetryDownload(context.WithoutCancel(ctx), job.Id)
			time.AfterFunc(storageRetryDelay, s.Wake)
			return false
		}
		return finish(wire.Failed, fault.Of(err))
	}
	defer unreserve()

	progress := s.lib.Progress(job.Id)
	downloadStart := time.Now()
	size, gotSha, err := s.downloadIpaFile(ctx, partial, job.Url, job.Sha256, job.Total, progress)
	downloadMs := time.Since(downloadStart).Milliseconds()
	if err != nil {
		s.lib.StorageFailure(err)
		s.report("store_ipa_download", err)
		if fault.Of(err) == fault.StorageFull {
			_ = s.db.RetryDownload(context.WithoutCancel(ctx), job.Id)
			time.AfterFunc(storageRetryDelay, s.Wake)
			return false
		}
		if errors.Is(ctx.Err(), context.DeadlineExceeded) || fault.Is(err, fault.DownloadTimeout) {
			return finish(wire.Failed, fault.DownloadTimeout)
		}
		if ctx.Err() != nil {
			return finish(wire.Canceled, "")
		}
		var code fault.Code
		if errors.As(err, &code) {
			return finish(wire.Failed, code)
		}
		return finish(wire.Failed, fault.DownloadFailed)
	}

	progress(applekit.DownloadProgress{Stage: "preparing"})
	repackStart := time.Now()
	repacked, repackErr := ipa.RepackIpaWithHash(ctx, partial, partial, ipa.RepackOptions{NormalizeZip: true})
	repackMs := time.Since(repackStart).Milliseconds()
	if repackErr != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return finish(wire.Failed, fault.DownloadTimeout)
		}
		if ctx.Err() != nil {
			return finish(wire.Canceled, "")
		}
		s.lib.StorageFailure(repackErr)
		s.report("store_ipa_normalize", repackErr)
		code := fault.InvalidPackage
		if fault.Of(repackErr) == fault.StorageFull {
			code = fault.StorageFull
		}
		return finish(wire.Failed, code)
	}
	if repacked.Sha256 != "" {
		gotSha, size = repacked.Sha256, repacked.Size
	} else if repacked.Changed || gotSha == "" {
		var hashErr error
		gotSha, size, hashErr = library.HashFile(partial)
		if hashErr != nil {
			s.lib.StorageFailure(hashErr)
			s.report("store_ipa_hash", hashErr)
			return finish(wire.Failed, fault.Of(hashErr))
		}
	}

	inspectStart := time.Now()
	dlInsp, inspErr := s.lib.InspectDownloadedFile(partial, true)
	inspectMs := time.Since(inspectStart).Milliseconds()
	if inspErr != nil {
		s.report("store_ipa_inspect", inspErr)
		code := fault.InvalidPackage
		if fault.Of(inspErr) == fault.StorageFull {
			code = fault.StorageFull
		}
		return finish(wire.Failed, code)
	}
	meta := dlInsp.Metadata
	cacheTrusted := dlInsp.CacheTrusted
	job.CdHash = cmp.Or(job.CdHash, dlInsp.CdHash)
	rawlog.Log("store download timings download_ms=%d repack_ms=%d inspect_ms=%d repacked=%t bytes=%d",
		downloadMs, repackMs, inspectMs, repacked.Changed, size)

	s.saveStoreIcon(ctx, job, partial)

	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return finish(wire.Failed, fault.DownloadTimeout)
	}
	if ctx.Err() != nil {
		return finish(wire.Canceled, "")
	}

	switch err = s.db.PublishStoreDownload(context.WithoutCancel(ctx), publishScope, partial, meta, job, size, gotSha, cacheTrusted); {
	case err == nil:
		if dlInsp.Details != nil {
			s.lib.CacheInspection(gotSha, s.db.PackageFilePath(job.Id, gotSha), *dlInsp.Details, dlInsp.VerifyStatus, dlInsp.VerifyFull)
		}
		rawlog.Log("store download status=done code=none")
		return true
	case fault.Is(err, fault.Canceled):
		return finish(wire.Canceled, "")
	}
	s.lib.StorageFailure(err)
	s.report("store_download_publish", err)
	return finish(wire.Failed, fault.Of(err))
}

func (s *Service) saveStoreIcon(ctx context.Context, job db.StoreJob, ipaPath string) {
	if job.IconPath != "" {
		if iconRaw, readErr := os.ReadFile(job.IconPath); readErr == nil {
			s.lib.Icons.FromBytes(ctx, job.Owner, job.AppId, iconRaw, "")
			return
		}
	}
	s.lib.Icons.FromIpa(ctx, job.Owner, job.AppId, ipaPath)
}

func blobFileMatches(path string, size int64) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular() && info.Size() == size
}

func (s *Service) tryCacheHit(ctx context.Context, scope db.Scope, job db.StoreJob, finish func(wire.DownloadStatus, fault.Code) bool) (bool, bool) {
	var hit db.CachedBlob
	var cacheTrusted bool
	var blobPath string

	unlock := s.lib.LockFilesRead()
	if job.Sha256 != "" {
		if candidate, ok, err := s.db.LookupBlobBySha256(ctx, job.Sha256); err == nil && ok && (job.Total == 0 || candidate.Size == job.Total) {
			p := s.db.BlobPath(candidate.BlobSha256)
			if blobFileMatches(p, candidate.Size) {
				if candidate.Trusted {
					hit, cacheTrusted, blobPath = candidate, true, p
				} else if s.lib.InspectPortable != nil {
					if inspected, _, trusted, inspErr := s.lib.InspectDownloadPortable(p, true); inspErr == nil && !inspected.NeedsZipNormalization {
						hit, cacheTrusted, blobPath = candidate, trusted, p
					}
				} else if bi, inspErr := s.lib.InspectBlob(candidate.BlobSha256, p); inspErr == nil && !bi.Details.NeedsZipNormalization {
					verify := bi.Verify
					if !bi.VerifyFull && bi.Details.CodeSign.CryptId != 0 && bi.Details.PortableManifest == ipa.PortableValid {
						verify = bi.Details.VerifyMainPortableRecipe(p)
					}
					hit, cacheTrusted, blobPath = candidate, library.IsTrustedPortable(bi.Details, verify), p
				}
			}
		}
	}
	if blobPath == "" && job.Bundle != "" && job.CdHash != "" {
		if candidate, ok, err := s.db.LookupTrustedBlobByCdHash(ctx, job.Bundle, job.CdHash); err == nil && ok {
			p := s.db.BlobPath(candidate.BlobSha256)
			if blobFileMatches(p, candidate.Size) {
				hit, cacheTrusted, blobPath = candidate, true, p
			}
		}
	}
	unlock()

	if blobPath == "" {
		return false, false
	}
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return true, finish(wire.Failed, fault.DownloadTimeout)
	}
	if ctx.Err() != nil {
		return true, finish(wire.Canceled, "")
	}
	switch err := s.db.PublishStoreCacheHit(context.WithoutCancel(ctx), scope, job, hit, cacheTrusted); {
	case err == nil:
		rawlog.Log("store download status=done cache_hit=true code=none")
		s.saveStoreIcon(ctx, job, blobPath)
		return true, true
	case fault.Is(err, fault.Canceled):
		return true, finish(wire.Canceled, "")
	case fault.Is(err, fault.MissingPackage):
		return false, false
	default:
		s.lib.StorageFailure(err)
		s.report("store_download_publish", err)
		return true, finish(wire.Failed, fault.Of(err))
	}
}

func (s *Service) downloadIpaFile(ctx context.Context, dstPath, rawUrl, expectedSha256 string, expectedTotal int64, progress func(applekit.DownloadProgress)) (int64, string, error) {
	reqCtx, cancelReq := context.WithCancel(rawlog.TraceHttp(ctx, "store"))
	defer cancelReq()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, rawUrl, nil)
	if err != nil {
		return 0, "", err
	}
	req.Header.Set("User-Agent", storeUserAgent)

	resp, err := s.http.Do(req)
	if err != nil {
		rawlog.Log("store download http error=%s", rawlog.Error(err))
		return 0, "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		rawlog.Log("store download http status=%d", resp.StatusCode)
		return 0, "", fmt.Errorf("storeclient: download %s returned %d", rawUrl, resp.StatusCode)
	}
	total := expectedTotal
	if resp.ContentLength > 0 {
		total = resp.ContentLength
	}
	if total > library.MaxTransferBytes {
		return 0, "", fault.FileTooLarge
	}

	file, err := os.OpenFile(dstPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return 0, "", err
	}
	defer file.Close()

	bw := bufio.NewWriterSize(file, downloadWriteBufLen)
	hasher := sha256.New()
	buf := make([]byte, downloadCopyBufferLen)
	var received int64
	lastProgress := time.Now()
	lastSpace := time.Now()

	var idleTimedOut atomic.Bool
	idleTimer := time.AfterFunc(downloadIdleTimeout, func() {
		idleTimedOut.Store(true)
		cancelReq()
		_ = resp.Body.Close()
	})
	defer idleTimer.Stop()

	for {
		if err := ctx.Err(); err != nil {
			return 0, "", err
		}
		idleTimer.Reset(downloadIdleTimeout)
		n, readErr := resp.Body.Read(buf)
		if n > 0 {
			received += int64(n)
			if received > library.MaxTransferBytes {
				return 0, "", fault.FileTooLarge
			}
			if _, wErr := bw.Write(buf[:n]); wErr != nil {
				return 0, "", wErr
			}
			_, _ = hasher.Write(buf[:n])
			now := time.Now()
			if now.Sub(lastSpace) >= spaceCheckInterval {
				if err := s.lib.CheckStorage(); err != nil {
					return 0, "", err
				}
				lastSpace = now
			}
			if now.Sub(lastProgress) >= progressInterval {
				progress(applekit.DownloadProgress{Received: received, Total: total, Stage: "downloading"})
				lastProgress = now
			}
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			if idleTimedOut.Load() {
				rawlog.Log("store download idle_timeout=true")
				return 0, "", fault.DownloadTimeout
			}
			return 0, "", readErr
		}
	}

	if err := bw.Flush(); err != nil {
		return 0, "", err
	}
	if err := file.Close(); err != nil {
		return 0, "", err
	}
	gotSha := hex.EncodeToString(hasher.Sum(nil))
	if expectedSha256 != "" && !strings.EqualFold(gotSha, expectedSha256) {
		rawlog.Log("store download checksum_mismatch=true")
		return 0, "", fmt.Errorf("storeclient: ipa sha256 mismatch: got %s want %s", gotSha, expectedSha256)
	}
	progress(applekit.DownloadProgress{Received: received, Total: received, Stage: "downloading"})
	return received, gotSha, nil
}
