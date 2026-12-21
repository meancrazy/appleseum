package db

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"appleseum/backend/internal/fault"
	"appleseum/backend/internal/paging"
	"appleseum/backend/internal/wire"

	"github.com/hyperion-cs/appleseum/applekit/ipa"
)

func BenchmarkEnqueueDownloads(b *testing.B) {
	dir := b.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "packages"), 0700); err != nil {
		b.Fatal(err)
	}
	s, err := Open(dir)
	if err != nil {
		b.Fatal(err)
	}
	defer s.Close()
	db := s.conn
	tx, err := db.Begin()
	if err != nil {
		b.Fatal(err)
	}
	defer tx.Rollback()
	var ids []int64
	for id := int64(1); id <= 500; id++ {
		if _, err := tx.Exec("INSERT INTO catalog(id,account_id,app_id,name,delisted) VALUES(?,'fixture',?,'Fixture',0)", strconv.FormatInt(id, 10), id); err != nil {
			b.Fatal(err)
		}
		ids = append(ids, id)
	}
	if err := tx.Commit(); err != nil {
		b.Fatal(err)
	}
	if _, err = db.Exec("INSERT INTO accounts(id) VALUES('fixture');INSERT INTO sessions(id,scope,csrf) VALUES('local','local','fixture')"); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := s.EnqueueDownloads(context.Background(), Scope{Owner: "fixture"}, "local", ids, nil); err != nil {
			b.Fatal(err)
		}
		b.StopTimer()
		if _, err := db.Exec("DELETE FROM packages"); err != nil {
			b.Fatal(err)
		}
		b.StartTimer()
	}
}

func TestPackagePublicationRollsBackFileAndMetadataAndCanRetry(t *testing.T) {
	for _, imported := range []bool{false, true} {
		t.Run(map[bool]string{false: "download", true: "import"}[imported], func(t *testing.T) {
			s := testStore(t)
			ctx := context.Background()
			id := NewId()
			partial := filepath.Join(s.Directory(), "packages", id+".partial")
			raw := []byte("synthetic package")
			metadata := ipa.Metadata{Bundle: "test.publication", Name: "Published app", Version: "7", DisplayVersion: "1.2.3", MinimumOs: "17.0"}
			if _, err := s.conn.Exec("INSERT INTO sessions(id,scope,csrf) VALUES('local','local','fixture')"); err != nil {
				t.Fatal(err)
			}
			if err := s.BeginImport(ctx, Import{Id: id, SessionId: "local", Name: "Pending", AppId: -1, Total: int64(len(raw))}); err != nil {
				t.Fatal(err)
			}
			if _, err := s.conn.Exec(`CREATE TRIGGER refuse_completion BEFORE UPDATE OF status ON downloads
 WHEN NEW.status='done' BEGIN SELECT RAISE(ABORT,'fixture completion failure'); END`); err != nil {
				t.Fatal(err)
			}
			publish := func() error {
				if err := os.WriteFile(partial, raw, 0o600); err != nil {
					t.Fatal(err)
				}
				if imported {
					return s.PublishImport(ctx, id, "", -2, partial, metadata, int64(len(raw)), "", "")
				}
				return s.PublishDownload(ctx, Scope{}, id, partial, metadata, int64(len(raw)), "", "", "", false)
			}
			read := func() (size sql.NullInt64, version, status string) {
				t.Helper()
				if err := s.conn.QueryRow("SELECT size,display_version,status FROM packages JOIN downloads ON package_id=id WHERE id=?", id).Scan(&size, &version, &status); err != nil {
					t.Fatal(err)
				}
				return
			}
			if err := publish(); err == nil {
				t.Fatal("publication unexpectedly succeeded")
			}
			if _, err := os.Stat(s.PackagePath(id)); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("failed publication left an IPA", err)
			}
			if size, version, status := read(); size.Valid || version != "" || status != "downloading" {
				t.Fatalf("failed publication changed metadata: %v %q %q", size, version, status)
			}
			if _, err := s.conn.Exec("DROP TRIGGER refuse_completion"); err != nil {
				t.Fatal(err)
			}
			if err := publish(); err != nil {
				t.Fatal("retry could not reuse storage", err)
			}
			if size, version, status := read(); size.Int64 != int64(len(raw)) || version != metadata.DisplayVersion || status != "done" {
				t.Fatalf("incomplete publication: %v %q %q", size, version, status)
			}
			if data, err := os.ReadFile(s.PackagePath(id)); err != nil || string(data) != string(raw) {
				t.Fatal("published bytes changed", err)
			}
		})
	}
}

func TestCanceledTransferIsNotPublished(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	id := NewId()
	if _, err := s.conn.Exec("INSERT INTO sessions(id,scope,csrf) VALUES('local','local','fixture')"); err != nil {
		t.Fatal(err)
	}
	if err := s.BeginImport(ctx, Import{Id: id, SessionId: "local", Name: "Pending", AppId: -1}); err != nil {
		t.Fatal(err)
	}
	if running, err := s.CancelDownload(ctx, Scope{}, id); err != nil || !running {
		t.Fatal("running transfer not marked canceling", running, err)
	}
	partial := filepath.Join(s.Directory(), "packages", id+".partial")
	if err := os.WriteFile(partial, []byte("late"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := s.PublishImport(ctx, id, "", -2, partial, ipa.Metadata{Bundle: "late"}, 4, "", ""); !errors.Is(err, fault.Canceled) {
		t.Fatal("canceled upload published", err)
	}
	if _, err := os.Stat(s.PackagePath(id)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("canceled upload left an IPA", err)
	}
	if err := s.FinishDownload(ctx, id, wire.Failed, fault.ImportFailed); err != nil {
		t.Fatal(err)
	}
	var status string
	if err := s.conn.QueryRow("SELECT status FROM downloads WHERE package_id=?", id).Scan(&status); err != nil || status != string(wire.Canceled) {
		t.Fatal("a late failure replaced the cancellation", status, err)
	}
}

func TestCacheHitAndCowBlobReplace(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	if _, err := s.conn.Exec("INSERT INTO accounts(id) VALUES('acc-a'),('acc-b'),('acc-c'); INSERT INTO sessions(id,scope,csrf) VALUES('s-a','public','c'),('s-b','public','c'),('s-c','public','c')"); err != nil {
		t.Fatal(err)
	}

	blobSha := strings.Repeat("1", 64)
	if err := os.WriteFile(s.BlobPath(blobSha), []byte("blob-1234"), 0o600); err != nil {
		t.Fatal(err)
	}
	pkgA := NewId()
	if _, err := s.conn.Exec("INSERT INTO packages(id,account_id,app_id,name,created_at,bundle,version,display_version,minimum_os,version_id,cd_hash,blob_sha256,cache_trusted,size,source) VALUES(?,'acc-a',555,'Demo','','com.example.demo','10','1.0','15.0','9001','cd9001',?,1,9,'appstore')", pkgA, blobSha); err != nil {
		t.Fatal(err)
	}

	// App Store cache hit for acc-b.
	hit, ok, err := s.LookupTrustedBlobByAppVersion(ctx, 555, "9001")
	if err != nil || !ok || hit.BlobSha256 != blobSha {
		t.Fatalf("LookupTrustedBlobByAppVersion = (%+v, %v, %v)", hit, ok, err)
	}
	pkgB := NewId()
	if err := s.BeginImport(ctx, Import{Id: pkgB, Owner: "acc-b", SessionId: "s-b", Name: "Demo", AppId: 555}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.conn.Exec("UPDATE packages SET source='appstore' WHERE id=?", pkgB); err != nil {
		t.Fatal(err)
	}
	if err := s.PublishDownloadCacheHit(ctx, Scope{Owner: "acc-b", Public: true}, pkgB, hit, "9001"); err != nil {
		t.Fatalf("PublishDownloadCacheHit: %v", err)
	}

	// Store cache hit for acc-c by cd_hash.
	storeHit, ok, err := s.LookupTrustedBlobByCdHash(ctx, "com.example.demo", "cd9001")
	if err != nil || !ok || storeHit.BlobSha256 != blobSha {
		t.Fatalf("LookupTrustedBlobByCdHash = (%+v, %v, %v)", storeHit, ok, err)
	}
	pkgC := NewId()
	if _, err := s.EnqueueStoreDownloads(ctx, Scope{Owner: "acc-c", Public: true}, "s-c", []StoreDownloadInput{{
		Id: pkgC, StoreId: "org/repo", Name: "Demo", Bundle: "com.example.demo", Version: "1.0", Build: "10", CdHash: "cd9001", AppId: 555, Size: 9,
	}}); err != nil {
		t.Fatal(err)
	}
	jobC, ok, err := s.ClaimStoreDownload(ctx)
	if err != nil || !ok {
		t.Fatalf("ClaimStoreDownload: ok=%v err=%v", ok, err)
	}
	if err := s.PublishStoreCacheHit(ctx, Scope{Owner: "acc-c", Public: true}, jobC, storeHit, true); err != nil {
		t.Fatalf("PublishStoreCacheHit: %v", err)
	}

	// CoW ReplacePackageBlob on pkgA with hosting SINF snapshot preserves blobSha for pkgB and pkgC.
	hostingId := NewId()
	if _, err := s.CreateHosting(ctx, Scope{}, NewHosting{Id: hostingId, SessionId: "s-a", Owner: "acc-a", Packages: []string{pkgA}, Limit: 8}); err != nil {
		t.Fatal(err)
	}
	newSha := strings.Repeat("2", 64)
	tmpPath := filepath.Join(s.Directory(), "packages", "cow.tmp")
	if err := os.WriteFile(tmpPath, []byte("cow-bytes-12"), 0o600); err != nil {
		t.Fatal(err)
	}
	trusted := true
	sinfs := map[string][]byte{"Payload/Demo.app/SC_Info/Demo.sinf": []byte("sinf")}
	if err := s.ReplacePackageBlob(ctx, pkgA, tmpPath, newSha, 12, "cd9001", &trusted, sinfs); err != nil {
		t.Fatalf("ReplacePackageBlob: %v", err)
	}
	if _, err := os.Stat(s.BlobPath(blobSha)); err != nil {
		t.Fatalf("original shared blob missing after CoW: %v", err)
	}
	if _, err := os.Stat(s.BlobPath(newSha)); err != nil {
		t.Fatalf("new CoW blob missing: %v", err)
	}
	gotSinfs, err := s.HostingPackageSinfs(ctx, hostingId, pkgA)
	if err != nil || string(gotSinfs["Payload/Demo.app/SC_Info/Demo.sinf"]) != "sinf" {
		t.Fatalf("hosting SINF snapshot missing: %+v err=%v", gotSinfs, err)
	}

	// ReplaceNormalizedBlob switches both pkgB and pkgC together and drops blobSha.
	normSha := strings.Repeat("3", 64)
	normTmp := filepath.Join(s.Directory(), "packages", "norm.tmp")
	if err := os.WriteFile(normTmp, []byte("norm-12345678"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := s.ReplaceNormalizedBlob(ctx, blobSha, pkgB, normTmp, normSha, 13); err != nil {
		t.Fatalf("ReplaceNormalizedBlob: %v", err)
	}
	if _, err := os.Stat(s.BlobPath(blobSha)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("replaced old blob still exists: %v", err)
	}
	if _, err := os.Stat(s.BlobPath(normSha)); err != nil {
		t.Fatalf("normalized blob missing: %v", err)
	}

	// Missing blob triggers fault.MissingPackage in PublishStoreCacheHit.
	if err := os.Remove(s.BlobPath(normSha)); err != nil {
		t.Fatal(err)
	}
	pkgMissing := NewId()
	if _, err := s.EnqueueStoreDownloads(ctx, Scope{Owner: "acc-a", Public: true}, "s-a", []StoreDownloadInput{{
		Id: pkgMissing, StoreId: "org/repo", Name: "Demo", Bundle: "com.example.demo", Version: "2.0", Build: "20", CdHash: "cd9002", AppId: 556, Size: 13,
	}}); err != nil {
		t.Fatal(err)
	}
	jobMissing, _, _ := s.ClaimStoreDownload(ctx)
	if err := s.PublishStoreCacheHit(ctx, Scope{Owner: "acc-a", Public: true}, jobMissing, CachedBlob{BlobSha256: normSha, Size: 13}, true); !errors.Is(err, fault.MissingPackage) {
		t.Fatalf("expected fault.MissingPackage when blob vanished, got %v", err)
	}
}

func TestSaveProgressOverlaysInMemoryAndSkipsRepeatedSqliteWrites(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "packages"), 0o700); err != nil {
		t.Fatal(err)
	}
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	pkgId := NewId()
	if _, err := s.conn.Exec(`
INSERT INTO accounts(id) VALUES('acc');
INSERT INTO sessions(id,scope,csrf) VALUES('local','local','csrf');
INSERT INTO packages(id,account_id,app_id,name,created_at,source) VALUES(?,'acc',42,'Demo','2026-12-21T00:00:00Z','appstore');
INSERT INTO downloads(package_id,session_id,status,received,total,speed) VALUES(?,'local','downloading',0,0,0);`, pkgId, pkgId); err != nil {
		t.Fatal(err)
	}

	// First update persists status + total.
	if err := s.SaveProgress(ctx, pkgId, Progress{Status: wire.Downloading, Received: 100, Total: 1_000, Speed: 10}); err != nil {
		t.Fatal(err)
	}
	// Repeated downloading updates with unchanged total stay in memory.
	if err := s.SaveProgress(ctx, pkgId, Progress{Status: wire.Downloading, Received: 500, Total: 1_000, Speed: 50}); err != nil {
		t.Fatal(err)
	}

	var dbReceived int64
	if err := s.conn.QueryRow("SELECT received FROM downloads WHERE package_id=?", pkgId).Scan(&dbReceived); err != nil {
		t.Fatal(err)
	}
	if dbReceived != 100 {
		t.Fatalf("expected SQLite received to stay at 100, got %d", dbReceived)
	}

	page, err := s.Library(ctx, Scope{Owner: "acc"}, Query{Sort: "createdAt", Page: paging.Page{Limit: 10}})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Items) != 1 || page.Items[0].Received != 500 || page.Items[0].Total != 1_000 || page.Items[0].Speed != 50 {
		t.Fatalf("expected live progress overlay in Library(), got %+v", page.Items)
	}

	// Status transition to preparing persists to SQLite.
	if err := s.SaveProgress(ctx, pkgId, Progress{Status: wire.Preparing, Received: 1_000, Total: 1_000, Speed: 0}); err != nil {
		t.Fatal(err)
	}
	var dbStatus string
	if err := s.conn.QueryRow("SELECT status FROM downloads WHERE package_id=?", pkgId).Scan(&dbStatus); err != nil {
		t.Fatal(err)
	}
	if dbStatus != string(wire.Preparing) {
		t.Fatalf("expected SQLite status=%q, got %q", wire.Preparing, dbStatus)
	}

	// Zero live total must not overwrite a known DB total/size.
	if err := s.SaveProgress(ctx, pkgId, Progress{Status: wire.Downloading, Received: 200, Total: 0, Speed: 20}); err != nil {
		t.Fatal(err)
	}
	page, err = s.Library(ctx, Scope{Owner: "acc"}, Query{Sort: "createdAt", Page: paging.Page{Limit: 10}})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Items) != 1 || page.Items[0].Total != 1_000 || page.Items[0].Size != 1_000 {
		t.Fatalf("expected DB total/size 1000 preserved when live.Total==0, got %+v", page.Items)
	}

	// Late SaveProgress after FinishDownload sees RowsAffected==0 and leaves maps empty.
	if err := s.FinishDownload(ctx, pkgId, wire.Failed, "download_failed"); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveProgress(ctx, pkgId, Progress{Status: wire.Downloading, Received: 999, Total: 1_000, Speed: 1}); err != nil {
		t.Fatal(err)
	}
	s.progressMu.Lock()
	_, hasProg := s.progress[pkgId]
	_, hasPers := s.persisted[pkgId]
	s.progressMu.Unlock()
	if hasProg || hasPers {
		t.Fatalf("expected stale progress dropped after FinishDownload, got progress=%v persisted=%v", hasProg, hasPers)
	}
}
