package session

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"os"
	"path/filepath"
	"time"

	"github.com/hyperion-cs/appleseum/applekit"
	"github.com/hyperion-cs/appleseum/applekit/ipa"

	"appleseum/backend/internal/account"
	"appleseum/backend/internal/db"
	"appleseum/backend/internal/fault"
	"appleseum/backend/internal/library"
	"appleseum/backend/internal/rawlog"
	"appleseum/backend/internal/wire"
)

const (
	downloadTimeout = 30 * time.Minute
)

// wakeWorker starts the queue; requires mu. The worker keeps the session key
// leased until the queue is empty.
func (w *Workspace) wakeWorker() {
	if !w.workerLease {
		if !w.retainSecrets() {
			return
		}
		w.workerLease = true
	}
	select {
	case w.wake <- struct{}{}:
	default:
	}
}

// Requires mu.
func (w *Workspace) releaseWorkerLease() {
	if w.workerLease {
		w.workerLease = false
		w.releaseSecretsLocked()
	}
}

// work drains the queue with three workers. Shared slots also limit other
// sessions of the same account and all transfers on the server.
func (w *Workspace) work() {
	done := make(chan bool, library.AccountTransfers)
	active := 0
	defer func() { w.mu.Lock(); w.releaseWorkerLease(); w.mu.Unlock() }()
	for {
		launch := false
		select {
		case <-w.ctx.Done():
			for active > 0 {
				<-done
				active--
			}
			return
		case <-w.wake:
			launch = true
		case more := <-done:
			active--
			launch = more
		}
		if launch && w.ctx.Err() == nil {
			for active < library.AccountTransfers {
				active++
				go func() { done <- w.download() }()
			}
		}
		w.mu.Lock()
		if active == 0 && len(w.wake) == 0 {
			w.releaseWorkerLease()
		}
		w.mu.Unlock()
	}
}

// download runs the next queued job and reports whether the queue may hold more.
func (w *Workspace) download() bool {
	s, lib := w.r.db, w.r.library
	if queued, err := s.Queued(w.ctx, w.Id); err != nil || !queued {
		lib.StorageFailure(err)
		w.r.cfg.Report("download_queue", err)
		return false
	}
	w.mu.Lock()
	identity, epoch, waiting := w.identity, w.accountCtx, w.login.required
	w.mu.Unlock()
	if identity == nil || waiting || epoch.Err() != nil {
		return false
	}
	if err := lib.WaitStorage(epoch); err != nil {
		return false
	}
	release, err := lib.DownloadSlot(epoch, identity.Owner)
	if err != nil {
		return false
	}
	defer release()
	if err = w.apple.Lock(epoch); err != nil {
		return false
	}
	w.mu.Lock()
	current := w.accountCtx == epoch && epoch.Err() == nil && !w.login.required
	w.mu.Unlock()
	if !current {
		w.apple.Unlock()
		return false
	}
	scope := w.Actor().Scope()
	scope.Owner = identity.Owner
	job, claimed, err := s.ClaimDownload(epoch, scope, w.Id)
	if err != nil || !claimed {
		w.apple.Unlock()
		lib.StorageFailure(err)
		w.r.cfg.Report("download_queue", err)
		return false
	}
	defer rawlog.Begin("appstore download")()
	ctx, cancel := context.WithTimeout(w.r.cfg.Trace(epoch), downloadTimeout)
	defer cancel()
	defer lib.Track(job.Id, cancel)()
	partial := filepath.Join(s.Directory(), "packages", job.Id+".partial")
	defer lib.RemoveTemporary(partial)
	defer lib.RemoveTemporary(partial + ".tmp")
	finish := func(status wire.DownloadStatus, code fault.Code) bool {
		rawlog.Log("appstore download status=%s code=%s", status, cmp.Or(code, "none"))
		lib.RemoveTemporary(partial)
		lib.RemoveTemporary(partial + ".tmp")
		err := s.FinishDownload(context.WithoutCancel(ctx), job.Id, status, code)
		lib.StorageFailure(err)
		w.r.cfg.Report("download_complete", err)
		return err == nil
	}
	if canceling, e := s.Canceling(ctx, job.Id); e != nil || canceling {
		w.apple.Unlock()
		if e != nil {
			lib.StorageFailure(e)
			return finish(wire.Failed, fault.Of(e))
		}
		return finish(wire.Canceled, "")
	}
	var transfer applekit.Download
	var info applekit.DownloadInfo
	err = w.call(ctx, func(session account.Session) error {
		var e error
		transfer, info, e = session.PrepareDownload(ctx, job.AppId, job.VersionId)
		return e
	})
	var code fault.Code
	if err != nil {
		// Session expiry/renewal is handled only during licensing, under apple.
		code = downloadFailure(err)
		if code == fault.DownloadFailed {
			code = w.appleFailure(ctx, err)
			if code != fault.SessionExpired {
				code = fault.DownloadFailed
			}
		}
	}
	w.apple.Unlock()
	resolvedVersionId := cmp.Or(info.VersionId, job.VersionId)
	if err == nil {
		alreadySaved, dupErr := s.ClaimResolvedVersion(ctx, scope, job.Id, job.AppId, resolvedVersionId, info.Version, info.Build)
		if dupErr != nil {
			if handled, ok := finishCtxErr(ctx, finish); handled {
				return ok
			}
			lib.StorageFailure(dupErr)
			w.r.cfg.Report("download_queue", dupErr)
			return finish(wire.Failed, fault.Of(dupErr))
		}
		if alreadySaved {
			return finish(wire.Canceled, "")
		}
		if job.AppId > 0 && resolvedVersionId != "" {
			if handled, ok := w.tryAppStoreCacheHit(ctx, scope, job.Id, job.AppId, resolvedVersionId, identity.Owner, finish); handled {
				return ok
			}
		}
	}
	var metadata ipa.Metadata
	var cdHash, blobSha256 string
	var cacheTrusted bool
	var size int64
	var dlInsp library.DownloadInspection
	capacityWait := false
	if err == nil {
		var unreserve func()
		defer func() {
			if unreserve != nil {
				unreserve()
			}
		}()
		downloadStart := time.Now()
		_, err = transfer(ctx, partial, lib.Progress(job.Id), applekit.DownloadOptions{
			MaxBytes:    library.MaxTransferBytes,
			IdleTimeout: 2 * time.Minute,
			BeforeWrite: func(total int64) error {
				var e error
				unreserve, e = lib.ReserveDownload(total)
				capacityWait = fault.Is(e, fault.StorageFull)
				return e
			},
			CheckSpace:   lib.CheckStorage,
			PrepareSinfs: w.prepareDownloadSinfs(identity.Owner),
			OnAssembled: func(shaHex string, n int64) {
				blobSha256 = shaHex
				size = n
			},
		})
		downloadMs := time.Since(downloadStart).Milliseconds()
		if err != nil {
			code = downloadFailure(err)
		}
		if err == nil {
			inspectStart := time.Now()
			var inspErr error
			dlInsp, inspErr = lib.InspectDownloadedFile(partial, true)
			if inspErr != nil {
				w.r.cfg.Report("ipa_inspect", inspErr)
				err = inspErr
				code = fault.InvalidPackage
				if fault.Of(inspErr) == fault.StorageFull {
					code = fault.StorageFull
				}
			} else {
				metadata = dlInsp.Metadata
				cdHash = dlInsp.CdHash
				cacheTrusted = dlInsp.CacheTrusted
			}
			if err == nil && blobSha256 == "" {
				var hashErr error
				blobSha256, size, hashErr = library.HashFile(partial)
				if hashErr != nil {
					err = hashErr
					code = fault.Of(hashErr)
				}
			}
			rawlog.Log("appstore download timings download_ms=%d inspect_ms=%d bytes=%d", downloadMs, time.Since(inspectStart).Milliseconds(), size)
		}
	}
	if err != nil {
		lib.StorageFailure(err)
		w.r.cfg.Report("ipa_download", err)
	}
	w.mu.Lock()
	waiting = w.accountCtx == epoch && w.login.required
	w.mu.Unlock()
	switch {
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		return finish(wire.Failed, fault.DownloadTimeout)
	case ctx.Err() != nil:
		return finish(wire.Canceled, "")
	case capacityWait || waiting && code != "":
		err := s.RetryDownload(context.WithoutCancel(ctx), job.Id)
		lib.StorageFailure(err)
		w.r.cfg.Report("download_complete", err)
		return err == nil
	case code != "":
		return finish(wire.Failed, code)
	}
	lib.Icons.FromIpa(ctx, identity.Owner, job.AppId, partial)
	if handled, ok := finishCtxErr(ctx, finish); handled {
		return ok
	}
	finalVersionId := cmp.Or(metadata.VersionId, resolvedVersionId)
	if cacheTrusted && metadata.Bundle != "" && cdHash != "" {
		if existing, ok, lookupErr := s.LookupTrustedBlobByCdHash(ctx, metadata.Bundle, cdHash); lookupErr == nil && ok && existing.BlobSha256 != blobSha256 {
			err = s.PublishDownloadCacheHit(context.WithoutCancel(ctx), scope, job.Id, existing, finalVersionId)
			if err == nil {
				lib.RemoveTemporary(partial)
			}
			if handled, ok := w.finishPublish(err, true, finish); handled {
				return ok
			}
		}
	}
	publishErr := s.PublishDownload(context.WithoutCancel(ctx), scope, job.Id, partial, metadata, size, finalVersionId, cdHash, blobSha256, cacheTrusted)
	if publishErr == nil && dlInsp.Details != nil {
		lib.CacheInspection(blobSha256, s.PackageFilePath(job.Id, blobSha256), *dlInsp.Details, dlInsp.VerifyStatus, dlInsp.VerifyFull)
	}
	_, ok := w.finishPublish(publishErr, false, finish)
	return ok
}

func finishCtxErr(ctx context.Context, finish func(wire.DownloadStatus, fault.Code) bool) (bool, bool) {
	switch {
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		return true, finish(wire.Failed, fault.DownloadTimeout)
	case ctx.Err() != nil:
		return true, finish(wire.Canceled, "")
	default:
		return false, false
	}
}

func (w *Workspace) finishPublish(err error, allowMissing bool, finish func(wire.DownloadStatus, fault.Code) bool) (bool, bool) {
	switch {
	case err == nil:
		rawlog.Log("appstore download status=done code=none")
		return true, true
	case fault.Is(err, fault.Canceled):
		return true, finish(wire.Canceled, "")
	case allowMissing && fault.Is(err, fault.MissingPackage):
		return false, false
	default:
		w.r.library.StorageFailure(err)
		w.r.cfg.Report("download_publish", err)
		return true, finish(wire.Failed, fault.Of(err))
	}
}

func (w *Workspace) openDrmSecret(ctx context.Context, owner string, report bool) (account.DrmKeySecret, bool) {
	if w.WaitDrm(ctx) != nil {
		return account.DrmKeySecret{}, false
	}
	rec, err := w.r.db.GetDrmKey(ctx, w.Id, owner)
	if err != nil {
		if report && !fault.Is(err, fault.NotFound) {
			w.r.cfg.Report("download_sinf_lookup", err)
		}
		return account.DrmKeySecret{}, false
	}
	if rec.Status != wire.DrmReady || len(rec.Secrets) == 0 {
		return account.DrmKeySecret{}, false
	}
	sessionKey := w.sessionKey()
	defer clear(sessionKey)
	if len(sessionKey) != account.KeySize {
		return account.DrmKeySecret{}, false
	}
	secret, err := account.OpenDrmKey(sessionKey, w.Id, owner, rec.Secrets)
	if err != nil {
		if report && !errors.Is(err, account.ErrKey) {
			w.r.cfg.Report("download_sinf_open", err)
		}
		return account.DrmKeySecret{}, false
	}
	return secret, true
}

func (w *Workspace) tryAppStoreCacheHit(ctx context.Context, scope db.Scope, jobId string, appId int64, versionId, owner string, finish func(wire.DownloadStatus, fault.Code) bool) (bool, bool) {
	s, lib := w.r.db, w.r.library
	hit, ok, err := s.LookupTrustedBlobByAppVersion(ctx, appId, versionId)
	if err != nil || !ok {
		return false, false
	}
	blobPath := s.BlobPath(hit.BlobSha256)
	unlock := lib.LockFilesRead()
	info, statErr := os.Stat(blobPath)
	if statErr != nil || !info.Mode().IsRegular() || info.Size() != hit.Size {
		unlock()
		return false, false
	}
	encrypted := false
	if manifest, readErr := ipa.ReadPortableManifest(blobPath); readErr == nil {
		manifest.Clear()
		encrypted = true
	} else if !errors.Is(readErr, os.ErrNotExist) {
		unlock()
		return false, false
	}
	unlock()

	if encrypted {
		secret, ok := w.openDrmSecret(ctx, owner, false)
		if !ok {
			return false, false
		}
		secret.Clear()
	}
	if handled, ok := finishCtxErr(ctx, finish); handled {
		return true, ok
	}
	err = s.PublishDownloadCacheHit(context.WithoutCancel(ctx), scope, jobId, hit, versionId)
	if err == nil {
		unlock = lib.LockFilesRead()
		if info, statErr := os.Stat(blobPath); statErr == nil && info.Mode().IsRegular() && info.Size() == hit.Size {
			lib.Icons.FromIpa(ctx, owner, appId, blobPath)
		}
		unlock()
	}
	return w.finishPublish(err, true, finish)
}

func (w *Workspace) prepareDownloadSinfs(owner string) func(context.Context, string, []applekit.SinfEntry) ([]byte, error) {
	return func(ctx context.Context, srcZipPath string, sinfs []applekit.SinfEntry) ([]byte, error) {
		if len(sinfs) == 0 {
			return nil, nil
		}
		secret, ok := w.openDrmSecret(ctx, owner, true)
		if !ok {
			return nil, nil
		}
		fpKeys, clearKeys := fairPlayKeys(secret.Keys)
		defer func() {
			clearKeys()
			secret.Clear()
		}()

		var missingKeyId uint32
		needsRefresh := false
		for _, entry := range sinfs {
			sinfUser, sinfKeyId, parseErr := applekit.SinfSelector(entry.Raw)
			if parseErr == nil && sinfUser == secret.User {
				if _, ok := applekit.SelectDecryptKey(fpKeys, sinfKeyId); !ok {
					missingKeyId = sinfKeyId
					needsRefresh = true
					break
				}
			}
		}
		if needsRefresh {
			if refreshed, ok := w.refreshDownloadDrmKeys(ctx, owner, missingKeyId); ok {
				clearKeys()
				secret.Clear()
				secret = refreshed
				fpKeys, clearKeys = fairPlayKeys(secret.Keys)
			}
		}

		recipes := make([]ipa.PortableSinfRecipe, 0, len(sinfs))
		defer func() {
			for i := range recipes {
				clear(recipes[i].InnerKey)
				clear(recipes[i].InnerIviv)
				clear(recipes[i].Righ)
			}
		}()
		verifyIdx := 0
		for i, entry := range sinfs {
			if ipa.IsMainAppSinfPath(entry.Path) {
				verifyIdx = i
				break
			}
		}
		for i, entry := range sinfs {
			recipe, ok, extractErr := applekit.ExtractSinfRecipeFromKeys(entry.Raw, secret.User, fpKeys)
			if extractErr != nil || !ok {
				rawlog.Log("download sinf extract skipped matched=%t error=%s", ok, rawlog.Error(extractErr))
				return nil, nil
			}
			if i == verifyIdx {
				verifyStatus, verifyErr := ipa.VerifyFairPlayKey(srcZipPath, entry.Path, recipe.InnerKey)
				if verifyErr != nil || verifyStatus == ipa.FairPlayVerifyMismatch || verifyStatus == ipa.FairPlayVerifyUnavailable {
					rawlog.Log("download sinf verify skipped status=%s error=%s", verifyStatus, rawlog.Error(verifyErr))
					recipe.Clear()
					return nil, nil
				}
			}
			recipes = append(recipes, ipa.PortableSinfRecipe{
				SinfPath:  entry.Path,
				InnerKey:  bytes.Clone(recipe.InnerKey[:]),
				InnerIviv: bytes.Clone(recipe.InnerIviv[:]),
				Righ:      bytes.Clone(recipe.Righ),
			})
			recipe.Clear()
		}
		encoded, err := ipa.EncodePortableManifest(recipes)
		if err != nil {
			rawlog.Log("download sinf encode skipped error=%s", rawlog.Error(err))
			return nil, nil
		}
		return encoded, nil
	}
}

func downloadFailure(err error) fault.Code {
	if errors.Is(err, applekit.ErrDownloadTooLarge) {
		return fault.FileTooLarge
	}
	var path *os.PathError
	var link *os.LinkError
	var code fault.Code
	if fault.Of(err) == fault.StorageFull || errors.As(err, &path) || errors.As(err, &link) {
		return fault.Of(err)
	}
	if errors.As(err, &code) {
		return code
	}
	return fault.DownloadFailed
}
