package db

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"os"
	"strings"
	"time"

	"github.com/hyperion-cs/appleseum/applekit/ipa"

	"appleseum/backend/internal/fault"
	"appleseum/backend/internal/wire"
)

const (
	cachedBlobCols = "blob_sha256,cd_hash,bundle,version,display_version,minimum_os,released_at,version_id,size,cache_trusted"
)

// running are transfers a worker or an upload is processing.
var running = statusList(wire.Downloading, wire.Preparing)

func now() string { return time.Now().UTC().Format(time.RFC3339Nano) }

func checkQueueLimits(ctx context.Context, tx *sql.Tx, scope Scope) error {
	accountLimit, serverLimit := 512, 512
	if scope.Public {
		accountLimit, serverLimit = 128, 4_096
	}
	var accountCount, serverCount int
	if err := tx.QueryRowContext(ctx, "SELECT count(*),COALESCE(sum(account_id=?),0) FROM transfers WHERE source IN ('appstore','store') AND status IN "+activeStatuses, scope.Owner).Scan(&serverCount, &accountCount); err != nil {
		return err
	}
	if accountCount > accountLimit || serverCount > serverLimit {
		return fault.QueueFull
	}
	return nil
}

// EnqueueDownloads queues missing versions, excluding duplicate active jobs.
func (d *Db) EnqueueDownloads(ctx context.Context, scope Scope, sessionId string, appIds []int64, versions map[int64]string) error {
	return d.tx(ctx, func(tx *sql.Tx) error {
		insert, err := tx.PrepareContext(ctx, "INSERT INTO packages(id,app_id,account_id,name,created_at,source) SELECT ?,app_id,account_id,name,?,'appstore' FROM catalog WHERE account_id=? AND app_id=? AND "+scope.catalogDownloadableVersion("?5"))
		if err != nil {
			return err
		}
		defer insert.Close()
		for _, appId := range appIds {
			id := NewId()
			versionId := versions[appId]
			result, err := insert.ExecContext(ctx, id, now(), scope.Owner, appId, versionId)
			if err != nil {
				return err
			}
			if n, err := result.RowsAffected(); err != nil || n == 0 {
				if err != nil {
					return err
				}
				continue
			}
			if _, err = tx.ExecContext(ctx, "INSERT INTO downloads(package_id,session_id,status,version_id) VALUES(?,?,?,?)", id, sessionId, wire.Queued, versionId); err != nil {
				return err
			}
		}
		return checkQueueLimits(ctx, tx, scope)
	})
}

func (d *Db) VersionAvailable(ctx context.Context, owner string, appId int64, versionId string) (bool, error) {
	return exists(ctx, d.conn, "SELECT 1 FROM app_versions WHERE account_id=? AND app_id=? AND version_id=? AND position>=0 AND version!=''", owner, appId, versionId)
}

type Import struct {
	Id, Owner, SessionId, Name string
	AppId, Total               int64
}

// BeginImport records an upload as a running transfer, like a download.
func (d *Db) BeginImport(ctx context.Context, input Import) error {
	return d.tx(ctx, func(tx *sql.Tx) error {
		// An empty owner is the local guest or the public service account.
		if _, err := tx.ExecContext(ctx, "INSERT OR IGNORE INTO accounts(id) VALUES(?)", input.Owner); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO packages(id,account_id,app_id,name,created_at,source) VALUES(?,?,?,?,?,'import')", input.Id, input.Owner, input.AppId, input.Name, now()); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, "INSERT INTO downloads(package_id,session_id,status,total) VALUES(?,?,?,?)", input.Id, input.SessionId, wire.Downloading, input.Total)
		return err
	})
}

// Queued reports whether the session has an App Store download waiting.
func (d *Db) Queued(ctx context.Context, sessionId string) (bool, error) {
	return exists(ctx, d.conn, "SELECT 1 FROM transfers WHERE session_id=? AND status=? AND source='appstore'", sessionId, wire.Queued)
}

type Job struct {
	Id, VersionId string
	AppId         int64
}

// ClaimDownload starts the session's oldest queued download; ok is false
// when none is waiting. Queued specific versions that became visible in the
// library meanwhile are canceled instead; empty version_id (latest) is verified
// against Apple's live latest version by the worker before CDN download.
func (d *Db) ClaimDownload(ctx context.Context, scope Scope, sessionId string) (job Job, ok bool, err error) {
	err = d.tx(ctx, func(tx *sql.Tx) error {
		saved := scope.savedVersionSql("p.app_id", "p.account_id", "downloads.version_id")
		if _, err := tx.ExecContext(ctx, "UPDATE downloads SET status=?,speed=0,error='' WHERE status=? AND session_id=? AND version_id!='' AND EXISTS(SELECT 1 FROM packages p WHERE p.id=downloads.package_id AND "+saved+")", wire.Canceled, wire.Queued, sessionId); err != nil {
			return err
		}
		return tx.QueryRowContext(ctx, `UPDATE downloads SET status=?,speed=0,error=''
 WHERE package_id=(SELECT id FROM transfers WHERE status=? AND session_id=? AND account_id=? AND source='appstore' ORDER BY id LIMIT 1)
 RETURNING package_id,(SELECT app_id FROM packages WHERE id=package_id),version_id`,
			wire.Downloading, wire.Queued, sessionId, scope.Owner).Scan(&job.Id, &job.AppId, &job.VersionId)
	})
	if errors.Is(err, sql.ErrNoRows) {
		return job, false, nil
	}
	return job, err == nil, err
}

// ClaimResolvedVersion checks within one transaction whether the resolved download
// is already published or has another active transfer, and records its version_id.
func (d *Db) ClaimResolvedVersion(ctx context.Context, scope Scope, id string, appId int64, versionId, displayVersion, build string) (bool, error) {
	var duplicate bool
	err := d.tx(ctx, func(tx *sql.Tx) error {
		alreadySaved, err := versionInLibrary(ctx, tx, scope, appId, versionId, displayVersion, build)
		if err != nil {
			return err
		}
		if alreadySaved {
			duplicate = true
			return nil
		}
		if versionId != "" {
			activeDup, err := exists(ctx, tx, "SELECT 1 FROM transfers j WHERE j.id!=? AND j.account_id=? AND j.app_id=? AND j.version_id=? AND j.status IN "+activeStatuses, id, scope.Owner, appId, versionId)
			if err != nil {
				return err
			}
			if activeDup {
				duplicate = true
				return nil
			}
			if _, err := tx.ExecContext(ctx, "UPDATE downloads SET version_id=? WHERE package_id=? AND version_id=''", versionId, id); err != nil {
				return err
			}
		}
		return nil
	})
	return duplicate, err
}

// RequeueFailedDownloads moves failed App Store and store downloads back into their queues
// while deduplicating active transfers and enforcing queue capacity limits.
func (d *Db) RequeueFailedDownloads(ctx context.Context, scope Scope, sessionId string, canRetryAppStore bool, ids []string) (appCount, storeCount int, err error) {
	if len(ids) == 0 {
		return 0, 0, nil
	}
	err = d.tx(ctx, func(tx *sql.Tx) error {
		appStmt, err := tx.PrepareContext(ctx, `UPDATE downloads SET session_id=?,status=?,received=0,total=0,speed=0,error=''
 WHERE package_id=? AND status=?
 AND EXISTS(SELECT 1 FROM packages p WHERE p.id=downloads.package_id AND p.account_id=? AND p.size IS NULL
  AND NOT EXISTS(SELECT 1 FROM transfers j WHERE j.account_id=p.account_id AND j.app_id=p.app_id AND j.version_id=downloads.version_id AND j.status IN `+activeStatuses+`))`)
		if err != nil {
			return err
		}
		defer appStmt.Close()

		storeOwnerGuard := "1=1"
		if !scope.ManagesAll() {
			storeOwnerGuard = "p.account_id=?"
		}
		storeDupScope := "1=1"
		storeReadyScope := "1=1"
		if !scope.shared() {
			storeDupScope = "p2.account_id=p.account_id"
			storeReadyScope = "rp.account_id=p.account_id"
		}
		storeStmt, err := tx.PrepareContext(ctx, `UPDATE downloads SET status=?,received=0,speed=0,error=''
 WHERE package_id=? AND status=?
 AND EXISTS(SELECT 1 FROM packages p WHERE p.id=downloads.package_id AND p.source='store' AND p.size IS NULL AND `+storeOwnerGuard+`
  AND NOT EXISTS(SELECT 1 FROM downloads d2 JOIN packages p2 ON p2.id=d2.package_id WHERE p2.id!=p.id AND `+storeDupScope+` AND p2.source='store' AND d2.store_bundle=downloads.store_bundle AND d2.store_cd_hash=downloads.store_cd_hash AND d2.status IN `+activeStatuses+`)
  AND NOT EXISTS(SELECT 1 FROM ready_packages rp WHERE `+storeReadyScope+` AND rp.bundle=downloads.store_bundle AND ((rp.cd_hash!='' AND downloads.store_cd_hash!='' AND rp.cd_hash=downloads.store_cd_hash) OR (rp.cd_hash='' AND rp.shown_version=downloads.store_version AND (downloads.store_build='' OR rp.version=downloads.store_build)))))`)
		if err != nil {
			return err
		}
		defer storeStmt.Close()

		for _, id := range ids {
			var src string
			rowErr := tx.QueryRowContext(ctx, "SELECT CASE WHEN p.source!='' THEN p.source WHEN p.app_id>0 THEN 'appstore' ELSE 'import' END FROM downloads d JOIN packages p ON p.id=d.package_id WHERE p.id=? AND d.status=?", id, wire.Failed).Scan(&src)
			if errors.Is(rowErr, sql.ErrNoRows) {
				continue
			}
			if rowErr != nil {
				return rowErr
			}
			switch src {
			case string(wire.PackageSourceAppStore):
				if !canRetryAppStore {
					continue
				}
				res, err := appStmt.ExecContext(ctx, sessionId, wire.Queued, id, wire.Failed, scope.Owner)
				if err != nil {
					return err
				}
				n, err := res.RowsAffected()
				if err != nil {
					return err
				}
				appCount += int(n)
			case string(wire.PackageSourceStore):
				args := []any{wire.Queued, id, wire.Failed}
				if !scope.ManagesAll() {
					args = append(args, scope.Owner)
				}
				res, err := storeStmt.ExecContext(ctx, args...)
				if err != nil {
					return err
				}
				n, err := res.RowsAffected()
				if err != nil {
					return err
				}
				storeCount += int(n)
			}
		}
		return checkQueueLimits(ctx, tx, scope)
	})
	if err != nil {
		return 0, 0, err
	}
	d.clearLiveProgress(ids...)
	d.terminalMu.Lock()
	for _, id := range ids {
		delete(d.terminal, id)
	}
	d.terminalMu.Unlock()
	return appCount, storeCount, nil
}

type Progress struct {
	Status          wire.DownloadStatus
	Received, Total int64
	Speed           float64
}

func (d *Db) clearLiveProgress(ids ...string) {
	d.progressMu.Lock()
	d.progressEpoch++
	for _, id := range ids {
		delete(d.progress, id)
		delete(d.persisted, id)
	}
	d.progressMu.Unlock()
}

// SaveProgress keeps live transfer progress in memory and writes to SQLite only on
// status transitions or when total size first becomes known.
func (d *Db) SaveProgress(ctx context.Context, id string, p Progress) error {
	total := max(p.Total, 0)
	p.Total = total

	d.progressMu.Lock()
	epoch := d.progressEpoch
	last, seen := d.persisted[id]
	shouldWrite := !seen || last.status != p.Status || (last.total == 0 && total > 0)
	if !shouldWrite {
		if d.progress == nil {
			d.progress = make(map[string]Progress)
		}
		d.progress[id] = p
		d.progressMu.Unlock()
		return nil
	}
	d.progressMu.Unlock()

	res, err := d.conn.ExecContext(ctx, "UPDATE downloads SET status=?,received=?,total=CASE WHEN ?>0 THEN ? ELSE total END,speed=? WHERE package_id=? AND status IN "+running, p.Status, p.Received, total, total, p.Speed, id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	d.progressMu.Lock()
	if n > 0 {
		if d.progressEpoch == epoch {
			if d.progress == nil {
				d.progress = make(map[string]Progress)
			}
			if d.persisted == nil {
				d.persisted = make(map[string]persistedProgress)
			}
			persistedTotal := total
			if persistedTotal == 0 {
				persistedTotal = d.persisted[id].total
			}
			d.progress[id] = p
			d.persisted[id] = persistedProgress{status: p.Status, total: persistedTotal}
		}
	} else {
		delete(d.progress, id)
		delete(d.persisted, id)
	}
	d.progressMu.Unlock()
	return nil
}

// CancelDownload cancels a waiting transfer at once and marks a running one
// canceling for whoever processes it. It reports whether the transfer was running.
func (d *Db) CancelDownload(ctx context.Context, scope Scope, id string) (bool, error) {
	var status wire.DownloadStatus
	err := d.tx(ctx, func(tx *sql.Tx) error {
		var owner string
		if err := tx.QueryRowContext(ctx, "SELECT status,account_id FROM transfers WHERE id=?", id).Scan(&status, &owner); err != nil {
			return found(err)
		}
		if !scope.Owns(owner) {
			return fault.NotFound
		}
		if status == wire.Done {
			return fault.ActionUnavailable
		}
		next := wire.Canceled
		if status == wire.Downloading || status == wire.Preparing || status == wire.Canceling {
			next = wire.Canceling
		}
		_, err := tx.ExecContext(ctx, "UPDATE downloads SET status=?,speed=0 WHERE package_id=?", next, id)
		status = next
		return err
	})
	if err == nil {
		d.clearLiveProgress(id)
	}
	return status == wire.Canceling, err
}

// Canceling reports whether someone asked to stop this running transfer.
func (d *Db) Canceling(ctx context.Context, id string) (bool, error) {
	return exists(ctx, d.conn, "SELECT 1 FROM downloads WHERE package_id=? AND status IN "+statusList(wire.Canceling, wire.Canceled), id)
}

// FinishDownload records how a transfer ended; a canceled one stays canceled.
func (d *Db) FinishDownload(ctx context.Context, id string, status wire.DownloadStatus, code fault.Code) error {
	d.clearLiveProgress(id)
	d.terminalMu.Lock()
	defer d.terminalMu.Unlock()
	end := transferEnd{status: status, code: code}
	err := d.finishDownload(ctx, id, end)
	if err != nil {
		if d.terminal == nil {
			d.terminal = make(map[string]transferEnd)
		}
		d.terminal[id] = end
	} else {
		delete(d.terminal, id)
	}
	return err
}

func (d *Db) finishDownload(ctx context.Context, id string, end transferEnd) error {
	stopped := statusList(wire.Canceling, wire.Canceled)
	_, err := d.conn.ExecContext(ctx, "UPDATE downloads SET speed=0,"+
		"status=CASE WHEN status IN "+stopped+" THEN ? ELSE ? END,"+
		"error=CASE WHEN status IN "+stopped+" THEN '' ELSE ? END WHERE package_id=?", wire.Canceled, end.status, end.code, id)
	return err
}

// RetryDownload queues an interrupted download again for the same session.
// Store downloads preserve total so storage capacity checks on retry still reserve the known IPA size.
func (d *Db) RetryDownload(ctx context.Context, id string) error {
	d.clearLiveProgress(id)
	_, err := d.conn.ExecContext(ctx, "UPDATE downloads SET status=?,received=0,total=CASE WHEN (SELECT source FROM packages WHERE id=downloads.package_id)='store' THEN total ELSE 0 END,speed=0,error='' WHERE package_id=? AND status IN "+running, wire.Queued, id)
	return err
}

func (d *Db) HasActiveDownloads(ctx context.Context, scope Scope) (bool, error) {
	if scope.ManagesAll() {
		return exists(ctx, d.conn, "SELECT 1 FROM downloads WHERE status IN "+activeStatuses)
	}
	return exists(ctx, d.conn, "SELECT 1 FROM transfers WHERE account_id=? AND status IN "+activeStatuses, scope.Owner)
}

func (d *Db) SessionTransfersRunning(ctx context.Context, sessionId string) (bool, error) {
	return exists(ctx, d.conn, "SELECT 1 FROM downloads WHERE session_id=? AND status IN "+statusList(wire.Downloading, wire.Preparing, wire.Canceling), sessionId)
}

func boolInt(v bool) int {
	if v {
		return 1
	}
	return 0
}

type CachedBlob struct {
	BlobSha256     string
	CdHash         string
	Bundle         string
	Version        string
	DisplayVersion string
	MinimumOs      string
	ReleasedAt     string
	VersionId      string
	Size           int64
	Trusted        bool
}

func (d *Db) lookupBlob(ctx context.Context, where string, args ...any) (CachedBlob, bool, error) {
	var b CachedBlob
	var trusted int
	err := d.conn.QueryRowContext(ctx, "SELECT "+cachedBlobCols+" FROM packages WHERE "+where, args...).
		Scan(&b.BlobSha256, &b.CdHash, &b.Bundle, &b.Version, &b.DisplayVersion, &b.MinimumOs, &b.ReleasedAt, &b.VersionId, &b.Size, &trusted)
	if errors.Is(err, sql.ErrNoRows) {
		return CachedBlob{}, false, nil
	}
	if err != nil {
		return CachedBlob{}, false, err
	}
	b.Trusted = trusted == 1
	return b, true, nil
}

func (d *Db) LookupBlobBySha256(ctx context.Context, sha256 string) (CachedBlob, bool, error) {
	sha256 = strings.ToLower(strings.TrimSpace(sha256))
	if !ValidBlobSha256(sha256) {
		return CachedBlob{}, false, nil
	}
	return d.lookupBlob(ctx, "blob_sha256=? AND blob_sha256!='' AND size IS NOT NULL ORDER BY cache_trusted DESC, id DESC LIMIT 1", sha256)
}

func (d *Db) LookupTrustedBlobByCdHash(ctx context.Context, bundle, cdHash string) (CachedBlob, bool, error) {
	if bundle == "" || cdHash == "" {
		return CachedBlob{}, false, nil
	}
	return d.lookupBlob(ctx, "size IS NOT NULL AND cache_trusted=1 AND bundle=? AND cd_hash=? AND cd_hash!='' AND blob_sha256!='' ORDER BY id DESC LIMIT 1", bundle, cdHash)
}

func (d *Db) LookupTrustedBlobByAppVersion(ctx context.Context, appId int64, versionId string) (CachedBlob, bool, error) {
	if appId <= 0 || versionId == "" {
		return CachedBlob{}, false, nil
	}
	return d.lookupBlob(ctx, "size IS NOT NULL AND cache_trusted=1 AND app_id=? AND version_id=? AND version_id!='' AND blob_sha256!='' ORDER BY id DESC LIMIT 1", appId, versionId)
}

func (d *Db) verifyBlobOnDiskTx(ctx context.Context, tx *sql.Tx, blobSha256 string, expectedSize int64) error {
	if !ValidBlobSha256(blobSha256) {
		return fault.MissingPackage
	}
	ok, err := exists(ctx, tx, "SELECT 1 FROM packages WHERE blob_sha256=? AND blob_sha256!='' AND size IS NOT NULL", blobSha256)
	if err != nil {
		return err
	}
	if !ok {
		return fault.MissingPackage
	}
	info, statErr := os.Stat(d.BlobPath(blobSha256))
	if statErr != nil || !info.Mode().IsRegular() || info.Size() != expectedSize {
		return fault.MissingPackage
	}
	return nil
}

func (d *Db) checkPublishDupTx(ctx context.Context, tx *sql.Tx, scope Scope, id string, check func(Scope, int64) (bool, error)) error {
	var appId int64
	var owner string
	if err := tx.QueryRowContext(ctx, "SELECT app_id,account_id FROM packages WHERE id=? AND size IS NULL", id).Scan(&appId, &owner); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return fault.Canceled
		}
		return err
	}
	if !scope.shared() && owner != "" {
		scope.Owner = owner
	}
	dup, err := check(scope, appId)
	if err != nil {
		return err
	}
	if dup {
		return fault.Canceled
	}
	return nil
}

// PublishDownload moves a finished download into the library unless it was canceled
// or an equivalent version is already visible in scope.
func (d *Db) PublishDownload(ctx context.Context, scope Scope, id, partial string, metadata ipa.Metadata, size int64, versionId, cdHash, blobSha256 string, cacheTrusted bool) error {
	resolvedVersion := cmp.Or(metadata.VersionId, versionId)
	display := cmp.Or(metadata.DisplayVersion, metadata.Version)
	return d.publish(ctx, id, partial, size, resolvedVersion, blobSha256,
		func(tx *sql.Tx) error {
			return d.checkPublishDupTx(ctx, tx, scope, id, func(checkScope Scope, appId int64) (bool, error) {
				if appId <= 0 {
					return false, nil
				}
				return versionInLibrary(ctx, tx, checkScope, appId, resolvedVersion, display, metadata.Version)
			})
		},
		"UPDATE packages SET bundle=?,version=?,display_version=?,minimum_os=?,size=?,version_id=?,released_at=?,cd_hash=?,blob_sha256=?,cache_trusted=? WHERE id=? AND size IS NULL",
		metadata.Bundle, metadata.Version, metadata.DisplayVersion, metadata.MinimumOs, size, resolvedVersion, metadata.ReleasedAt, cdHash, strings.ToLower(strings.TrimSpace(blobSha256)), boolInt(cacheTrusted), id)
}

// PublishDownloadCacheHit publishes an App Store download using an existing trusted blob on disk.
func (d *Db) PublishDownloadCacheHit(ctx context.Context, scope Scope, id string, hit CachedBlob, versionId string) error {
	meta := ipa.Metadata{
		Bundle:         hit.Bundle,
		Version:        hit.Version,
		DisplayVersion: hit.DisplayVersion,
		MinimumOs:      hit.MinimumOs,
		ReleasedAt:     hit.ReleasedAt,
		VersionId:      cmp.Or(versionId, hit.VersionId),
	}
	return d.PublishDownload(ctx, scope, id, "", meta, hit.Size, versionId, hit.CdHash, hit.BlobSha256, true)
}

// PublishImport moves an uploaded IPA into the uploader's library unless it was canceled.
func (d *Db) PublishImport(ctx context.Context, id, owner string, appId int64, partial string, metadata ipa.Metadata, size int64, cdHash, blobSha256 string) error {
	blobSha256 = strings.ToLower(strings.TrimSpace(blobSha256))
	return d.publish(ctx, id, partial, size, metadata.VersionId, blobSha256, nil,
		"UPDATE packages SET app_id=?,name=?,bundle=?,version=?,display_version=?,minimum_os=?,size=?,version_id=?,released_at=?,cd_hash=?,blob_sha256=?,cache_trusted=0 WHERE id=? AND account_id=? AND size IS NULL",
		appId, metadata.Name, metadata.Bundle, metadata.Version, metadata.DisplayVersion, metadata.MinimumOs, size, metadata.VersionId, metadata.ReleasedAt, cdHash, blobSha256, id, owner)
}

// publish places or verifies the package file only after both rows accepted the change;
// a failed commit removes a newly created target file, and post-commit cleanup of a
// superseded temp file never turns a committed publication into a failure.
func (d *Db) publish(ctx context.Context, id, partial string, size int64, versionId, blobSha256 string, preCheck func(*sql.Tx) error, update string, args ...any) error {
	blobSha256 = strings.ToLower(strings.TrimSpace(blobSha256))
	path := d.PackageFilePath(id, blobSha256)
	created := false
	reused := false
	err := d.tx(ctx, func(tx *sql.Tx) error {
		if partial == "" {
			if err := d.verifyBlobOnDiskTx(ctx, tx, blobSha256, size); err != nil {
				return err
			}
		}
		if preCheck != nil {
			if err := preCheck(tx); err != nil {
				return err
			}
		}
		n, err := changed(ctx, tx, "UPDATE downloads SET status=?,received=?,total=?,speed=0,error='',version_id=CASE WHEN version_id='' THEN ? ELSE version_id END WHERE package_id=? AND status IN "+running, wire.Done, size, size, versionId, id)
		if err == nil && n == 1 {
			n, err = changed(ctx, tx, update, args...)
		}
		if err != nil {
			return err
		}
		if n != 1 {
			return fault.Canceled
		}
		if partial == "" {
			return nil
		}
		if blobSha256 != "" {
			created, reused, err = placeBlobFile(partial, path, size)
			return err
		}
		if err = os.Rename(partial, path); err != nil {
			return err
		}
		created = true
		return nil
	})
	if err != nil && created {
		if removeErr := os.Remove(path); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
			err = errors.Join(err, removeErr)
		}
	}
	if err == nil && reused {
		_ = os.Remove(partial)
	}
	if err == nil {
		d.clearLiveProgress(id)
	}
	return err
}

// FlushTransfers retries terminal states that could not be written (for example
// while SQLite's volume was full). Their effective state remains visible in memory.
func (d *Db) FlushTransfers(ctx context.Context) error {
	d.terminalMu.Lock()
	defer d.terminalMu.Unlock()
	for id, end := range d.terminal {
		if err := d.finishDownload(ctx, id, end); err != nil {
			return err
		}
		delete(d.terminal, id)
	}
	return nil
}

// StoreDownloadInput describes one store version queued for download.
type StoreDownloadInput struct {
	Id, StoreId, Name, Bundle, Version, Build, MinOs, ReleasedAt, CdHash, Url, Sha256, IconPath string
	AppId, Size                                                                                 int64
}

// StoreJob is a claimed store download task.
type StoreJob struct {
	Id, Owner, StoreId, Name, Bundle, Version, Build, MinOs, ReleasedAt, CdHash, Url, Sha256, IconPath string
	AppId, Total                                                                                       int64
}

func storeVersionInLibrary(ctx context.Context, tx *sql.Tx, scope Scope, bundle, cdHash, shownVersion, build string) (bool, error) {
	if bundle == "" {
		return false, nil
	}
	readyScope := "1=1"
	var args []any
	if !scope.shared() {
		readyScope = "account_id=?"
		args = append(args, scope.Owner)
	}
	if cdHash != "" {
		args = append(args, bundle, cdHash, shownVersion, build, build)
		return exists(ctx, tx, "SELECT 1 FROM ready_packages WHERE "+readyScope+" AND bundle=? AND ((cd_hash!='' AND cd_hash=?) OR (cd_hash='' AND shown_version=? AND (?='' OR version=?)))", args...)
	}
	args = append(args, bundle, shownVersion, build, build)
	return exists(ctx, tx, "SELECT 1 FROM ready_packages WHERE "+readyScope+" AND bundle=? AND shown_version=? AND (?='' OR version=?)", args...)
}

// EnqueueStoreDownloads queues store versions into packages/downloads, skipping duplicates already in scope.
func (d *Db) EnqueueStoreDownloads(ctx context.Context, scope Scope, sessionId string, items []StoreDownloadInput) (int, error) {
	if len(items) == 0 {
		return 0, nil
	}
	var enqueued int
	err := d.tx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, "INSERT OR IGNORE INTO accounts(id) VALUES(?)", scope.Owner); err != nil {
			return err
		}
		activeScope := "1=1"
		if !scope.shared() {
			activeScope = "p.account_id=?"
		}
		for _, item := range items {
			dupReady, err := storeVersionInLibrary(ctx, tx, scope, item.Bundle, item.CdHash, item.Version, item.Build)
			if err != nil {
				return err
			}
			if dupReady {
				continue
			}
			activeArgs := []any{}
			if !scope.shared() {
				activeArgs = append(activeArgs, scope.Owner)
			}
			activeArgs = append(activeArgs, item.Bundle, item.CdHash)
			dupActive, err := exists(ctx, tx, "SELECT 1 FROM downloads d JOIN packages p ON p.id=d.package_id WHERE "+activeScope+" AND p.source='store' AND d.status IN "+activeStatuses+" AND d.store_bundle=? AND d.store_cd_hash=?", activeArgs...)
			if err != nil {
				return err
			}
			if dupActive {
				continue
			}
			if _, err := tx.ExecContext(ctx, "INSERT INTO packages(id,account_id,app_id,name,created_at,source,source_store) VALUES(?,?,?,?,?,'store',?)",
				item.Id, scope.Owner, item.AppId, item.Name, now(), item.StoreId); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO downloads(package_id,session_id,status,total,store_id,store_url,store_sha256,store_bundle,store_version,store_build,store_min_os,store_released_at,store_cd_hash,store_icon_path)
 VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
				item.Id, sessionId, wire.Queued, item.Size, item.StoreId, item.Url, item.Sha256, item.Bundle, item.Version, item.Build, item.MinOs, item.ReleasedAt, item.CdHash, item.IconPath); err != nil {
				return err
			}
			enqueued++
		}
		return checkQueueLimits(ctx, tx, scope)
	})
	return enqueued, err
}

// HasQueuedStoreDownloads reports whether any store download is waiting in the queue.
func (d *Db) HasQueuedStoreDownloads(ctx context.Context) (bool, error) {
	return exists(ctx, d.conn, "SELECT 1 FROM downloads d JOIN packages p ON p.id=d.package_id WHERE d.status=? AND p.source='store'", wire.Queued)
}

// ClaimStoreDownload claims the oldest queued store download.
func (d *Db) ClaimStoreDownload(ctx context.Context) (job StoreJob, ok bool, err error) {
	err = d.tx(ctx, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, `UPDATE downloads SET status=?,speed=0,error=''
 WHERE package_id=(SELECT d.package_id FROM downloads d JOIN packages p ON p.id=d.package_id WHERE d.status=? AND p.source='store' ORDER BY d.package_id LIMIT 1)
 RETURNING package_id,(SELECT account_id FROM packages WHERE id=package_id),(SELECT app_id FROM packages WHERE id=package_id),(SELECT name FROM packages WHERE id=package_id),store_id,store_url,store_sha256,store_bundle,store_version,store_build,store_min_os,store_released_at,store_cd_hash,store_icon_path,total`,
			wire.Downloading, wire.Queued).Scan(
			&job.Id, &job.Owner, &job.AppId, &job.Name, &job.StoreId, &job.Url, &job.Sha256, &job.Bundle,
			&job.Version, &job.Build, &job.MinOs, &job.ReleasedAt, &job.CdHash, &job.IconPath, &job.Total,
		)
	})
	if errors.Is(err, sql.ErrNoRows) {
		return job, false, nil
	}
	return job, err == nil, err
}

// PublishStoreDownload moves a finished store download into the library unless canceled or duplicated.
func (d *Db) PublishStoreDownload(ctx context.Context, scope Scope, partial string, meta ipa.Metadata, job StoreJob, size int64, blobSha256 string, cacheTrusted bool) error {
	blobSha256 = strings.ToLower(strings.TrimSpace(blobSha256))
	bundle := cmp.Or(meta.Bundle, job.Bundle)
	version := cmp.Or(meta.Version, job.Build)
	displayVersion := cmp.Or(meta.DisplayVersion, job.Version)
	minOs := cmp.Or(meta.MinimumOs, job.MinOs)
	releasedAt := cmp.Or(job.ReleasedAt, meta.ReleasedAt)
	name := cmp.Or(job.Name, meta.Name, bundle)
	versionId := meta.VersionId
	return d.publish(ctx, job.Id, partial, size, versionId, blobSha256,
		func(tx *sql.Tx) error {
			return d.checkPublishDupTx(ctx, tx, scope, job.Id, func(checkScope Scope, _ int64) (bool, error) {
				return storeVersionInLibrary(ctx, tx, checkScope, bundle, job.CdHash, displayVersion, version)
			})
		},
		"UPDATE packages SET name=?,bundle=?,version=?,display_version=?,minimum_os=?,size=?,version_id=?,released_at=?,cd_hash=?,blob_sha256=?,cache_trusted=? WHERE id=? AND size IS NULL",
		name, bundle, version, displayVersion, minOs, size, versionId, releasedAt, job.CdHash, blobSha256, boolInt(cacheTrusted), job.Id)
}

// PublishStoreCacheHit publishes a store download using an existing blob on disk.
func (d *Db) PublishStoreCacheHit(ctx context.Context, scope Scope, job StoreJob, hit CachedBlob, cacheTrusted bool) error {
	job.CdHash = cmp.Or(job.CdHash, hit.CdHash)
	meta := ipa.Metadata{
		Bundle:         cmp.Or(job.Bundle, hit.Bundle),
		Version:        cmp.Or(job.Build, hit.Version),
		DisplayVersion: cmp.Or(job.Version, hit.DisplayVersion),
		MinimumOs:      cmp.Or(job.MinOs, hit.MinimumOs),
		ReleasedAt:     cmp.Or(job.ReleasedAt, hit.ReleasedAt),
		VersionId:      hit.VersionId,
	}
	return d.PublishStoreDownload(ctx, scope, "", meta, job, hit.Size, hit.BlobSha256, cacheTrusted)
}
