package db

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"slices"
	"strings"

	"appleseum/backend/internal/fault"
	"appleseum/backend/internal/wire"
)

const (
	blobDedupKeySql = "CASE WHEN blob_sha256!='' THEN 'sha:'||blob_sha256 ELSE 'id:'||id END"
	versionOrderSql = "released_at DESC, CASE WHEN version_id GLOB '[0-9]*' AND version_id NOT GLOB '*[^0-9]*' THEN CAST(version_id AS INTEGER) ELSE 0 END DESC, created_at DESC, id DESC"
)

var librarySorts = map[string]sortKey{
	"name":      {expr: "name COLLATE APP_TEXT"},
	"status":    {expr: "status"},
	"version":   {expr: "version COLLATE APP_TEXT"},
	"size":      {expr: "size", numeric: true},
	"speed":     {expr: "speed", numeric: true},
	"createdAt": {expr: "created_at"},
}

func (d *Db) libraryGroupedCte(scope Scope, mine bool, search string) (string, []any) {
	metaRef := scopeBundleMeta(scope)
	readyWhere, readyArgs := scope.readyFilter(mine)
	readyWhere, readyArgs = d.librarySearchFilter(readyWhere, readyArgs, search, metaRef)
	transferWhere, transferArgs := scope.transferFilter()
	transferWhere, transferArgs = d.librarySearchFilter(transferWhere, transferArgs, search, metaRef)

	groupKey, groupArgs := d.groupKeyExpr("")
	displayName, nameArgs := d.packageDisplayNameExpr("", metaRef)
	prodId, prodArgs := d.storeProductIdExpr("")
	cte := `WITH visible_ready AS (
  SELECT id,account_id,app_id,(` + displayName + `) AS name,name AS bundle_name,shown_version,minimum_os,released_at,size,created_at,version_id,source,source_store,bundle,blob_sha256,
   (` + blobDedupKeySql + `) AS dedup_key,
   (` + prodId + `) AS product_id,
   (` + groupKey + `) AS group_key,
   (? OR account_id=?) AS can_manage
  FROM ready_packages ` + readyWhere + `
 ),
 deduped_ready AS (
  SELECT id,account_id,app_id,name,bundle_name,shown_version,minimum_os,released_at,size,version_id,source,source_store,bundle,blob_sha256,product_id,group_key,
   MAX(created_at) OVER (PARTITION BY group_key, dedup_key) AS max_created_at,
   MAX(can_manage) OVER (PARTITION BY group_key, dedup_key) AS max_can_manage,
   ROW_NUMBER() OVER (PARTITION BY group_key, dedup_key ORDER BY (account_id=?) DESC, ` + versionOrderSql + `) AS blob_rn
  FROM visible_ready
 ),
 ranked_ready AS (
  SELECT id,account_id,app_id,name,bundle_name,shown_version,minimum_os,released_at,size,source,source_store,bundle,blob_sha256,product_id,
   MAX(created_at) OVER (PARTITION BY group_key) AS created_at,
   MAX(can_manage) OVER (PARTITION BY group_key) AS can_manage,
   COUNT(*) OVER (PARTITION BY group_key) AS version_count,
   group_key,
   ROW_NUMBER() OVER (PARTITION BY group_key ORDER BY ` + versionOrderSql + `) AS rn
  FROM (SELECT id,account_id,app_id,name,bundle_name,shown_version,minimum_os,released_at,size,version_id,source,source_store,bundle,blob_sha256,product_id,group_key,max_created_at AS created_at,max_can_manage AS can_manage FROM deduped_ready WHERE blob_rn=1)
 ),
 grouped_library AS (
  SELECT id,account_id,app_id,name,bundle_name,shown_version AS version,minimum_os,released_at,size,created_at,
   'done' AS status,size AS received,size AS total,0 AS speed,'' AS error,
   can_manage,version_count,group_key,source,source_store,bundle,blob_sha256,product_id
  FROM ranked_ready WHERE rn=1
  UNION ALL
  SELECT id,account_id,app_id,(` + displayName + `) AS name,name AS bundle_name,'','','',total,created_at,
   status,received,total,speed,error,
   (? OR account_id=?) AS can_manage,1 AS version_count,'t:'||id AS group_key,source,source_store,bundle,'' AS blob_sha256,(` + prodId + `) AS product_id
  FROM transfers ` + transferWhere + `
 )`
	args := slices.Concat(
		nameArgs, prodArgs, groupArgs,
		[]any{scope.ManagesAll(), scope.Owner}, readyArgs,
		[]any{scope.Owner},
		nameArgs,
		[]any{scope.ManagesAll(), scope.Owner}, prodArgs, transferArgs,
	)
	return cte, args
}

func (d *Db) Library(ctx context.Context, scope Scope, q Query) (wire.LibraryPage, error) {
	cte, cteArgs := d.libraryGroupedCte(scope, q.Mine, q.Search)
	page, err := readPage(ctx, d.conn, list{
		cte:     cte,
		cteArgs: cteArgs,
		columns: "id,app_id,name,bundle_name,version,minimum_os,released_at,version_count,size,created_at,status,received,total,speed,error," +
			scope.packageIconSql("grouped_library") + "," +
			"can_manage,source,source_store,bundle,product_id",
		source: "grouped_library", where: "WHERE 1=1", sorts: librarySorts,
	}, q, func(item *wire.LibraryItem) ([]any, *string) {
		return []any{&item.Id, &item.AppId, &item.Name, &item.BundleName, &item.Version, &item.MinimumOs, &item.ReleasedAt, &item.VersionCount,
			&item.Size, &item.CreatedAt, &item.Status, &item.Received, &item.Total, &item.Speed, &item.Error, &item.Icon, &item.CanManage, &item.Source, &item.SourceStore, &item.Bundle, &item.ProductId}, &item.Cursor
	})
	d.progressMu.Lock()
	d.terminalMu.Lock()
	for i := range page.Items {
		item := &page.Items[i]
		if end, ok := d.terminal[item.Id]; ok {
			item.Status, item.Error, item.Speed = end.status, end.code, 0
			if item.Status == wire.Canceling || item.Status == wire.Canceled {
				item.Status, item.Error = wire.Canceled, ""
			}
			continue
		}
		if item.Status == wire.Queued || item.Status == wire.Downloading || item.Status == wire.Preparing {
			if live, ok := d.progress[item.Id]; ok {
				item.Status = live.Status
				item.Received = live.Received
				if live.Total > 0 {
					item.Total = live.Total
					item.Size = live.Total
				}
				item.Speed = live.Speed
			}
		}
	}
	d.terminalMu.Unlock()
	d.progressMu.Unlock()
	return page, err
}

type LibraryEntry struct {
	Id, Owner, GroupKey, BlobSha256 string
	AppId                           int64
	Status                          wire.DownloadStatus
	Source                          wire.PackageSource
}

// LibrarySelection resolves a selection to visible entries. Explicit IDs must
// all be visible; a bounded selection fails rather than truncates.
func (d *Db) LibrarySelection(ctx context.Context, scope Scope, input wire.Selection, bounded bool) ([]LibraryEntry, error) {
	f := input.Filter
	where, args := scope.libraryFilter(f != nil && f.Mine)
	if f != nil {
		where, args = d.librarySearchFilter(where, args, f.Query, scopeBundleMeta(scope))
	} else {
		where += " AND id IN (SELECT value FROM json_each(?))"
		args = append(args, jsonArray[string](input.Ids))
	}
	groupSql, groupArgs := d.groupKeyExpr("r")
	query := "SELECT id,app_id,status,account_id,source," +
		"CASE WHEN status='done' THEN COALESCE((SELECT " + groupSql + " FROM ready_packages r WHERE r.id=library.id),'') ELSE '' END," +
		"blob_sha256 " +
		"FROM library " + where + " ORDER BY id"
	allArgs := slices.Concat(groupArgs, args)
	if bounded {
		query += " LIMIT ?"
		allArgs = append(allArgs, wire.MaxSelectionSize+1)
	}
	entries, err := collect(ctx, d.conn, func(row scanner) (LibraryEntry, error) {
		var e LibraryEntry
		return e, row.Scan(&e.Id, &e.AppId, &e.Status, &e.Owner, &e.Source, &e.GroupKey, &e.BlobSha256)
	}, query, allArgs...)
	switch {
	case err != nil:
		return nil, err
	case bounded && len(entries) > wire.MaxSelectionSize:
		return nil, fault.SelectionTooLarge
	case f == nil && len(entries) != len(input.Ids):
		return nil, fault.NotFound
	}
	return entries, nil
}

type GroupedLibraryEntry struct {
	LibraryEntry
	CanManage    bool
	VersionCount int
}

func (d *Db) collectGroupedSelection(ctx context.Context, query string, args []any, bounded bool, exactCount int) ([]GroupedLibraryEntry, error) {
	if bounded {
		query += " LIMIT ?"
		args = append(args, wire.MaxSelectionSize+1)
	}
	entries, err := collect(ctx, d.conn, func(row scanner) (GroupedLibraryEntry, error) {
		var e GroupedLibraryEntry
		return e, row.Scan(&e.Id, &e.AppId, &e.Status, &e.Owner, &e.Source, &e.GroupKey, &e.BlobSha256, &e.CanManage, &e.VersionCount)
	}, query, args...)
	switch {
	case err != nil:
		return nil, err
	case bounded && len(entries) > wire.MaxSelectionSize:
		return nil, fault.SelectionTooLarge
	case exactCount >= 0 && len(entries) != exactCount:
		return nil, fault.NotFound
	}
	return entries, nil
}

// LibraryGroupedSelection resolves a selection against grouped library rows.
func (d *Db) LibraryGroupedSelection(ctx context.Context, scope Scope, input wire.Selection, bounded bool) ([]GroupedLibraryEntry, error) {
	if f := input.Filter; f != nil {
		cte, cteArgs := d.libraryGroupedCte(scope, f.Mine, f.Query)
		query := cte + " SELECT id,app_id,status,account_id,source,group_key,blob_sha256,can_manage,version_count FROM grouped_library ORDER BY id"
		return d.collectGroupedSelection(ctx, query, cteArgs, bounded, -1)
	}

	readyWhere, readyArgs := scope.readyFilter(false)
	where, args := scope.libraryFilter(false)
	where += " AND id IN (SELECT value FROM json_each(?))"
	args = append(args, jsonArray[string](input.Ids))
	groupSql, groupArgs := d.groupKeyExpr("")
	cte := `WITH selected AS (
  SELECT id,app_id,status,account_id,source FROM library ` + where + `
 ),
 selected_groups AS (
  SELECT DISTINCT (` + groupSql + `) AS group_key FROM ready_packages ` + readyWhere + ` AND id IN (SELECT id FROM selected)
 ),
 visible_ready AS (
  SELECT id,account_id,blob_sha256,(` + blobDedupKeySql + `) AS dedup_key,(` + groupSql + `) AS group_key,(? OR account_id=?) AS can_manage
  FROM ready_packages ` + readyWhere + ` AND (` + groupSql + `) IN (SELECT group_key FROM selected_groups)
 ),
 group_stats AS (
  SELECT group_key,COUNT(DISTINCT dedup_key) AS version_count,MAX(can_manage) AS can_manage
  FROM visible_ready GROUP BY group_key
 )`
	query := cte + ` SELECT s.id,s.app_id,s.status,s.account_id,s.source,COALESCE(vr.group_key,''),COALESCE(vr.blob_sha256,''),
  CASE WHEN s.status='done' THEN COALESCE(gs.can_manage,0) ELSE (? OR s.account_id=?) END,
  CASE WHEN s.status='done' THEN COALESCE(gs.version_count,1) ELSE 1 END
 FROM selected s
 LEFT JOIN visible_ready vr ON vr.id=s.id
 LEFT JOIN group_stats gs ON gs.group_key=vr.group_key
 ORDER BY s.id`
	allArgs := slices.Concat(
		args,
		groupArgs, readyArgs,
		groupArgs, []any{scope.ManagesAll(), scope.Owner}, readyArgs, groupArgs,
		[]any{scope.ManagesAll(), scope.Owner},
	)
	return d.collectGroupedSelection(ctx, query, allArgs, bounded, len(input.Ids))
}

// SelectReadyEntries resolves either a filter-based grouped selection or explicit package IDs.
func (d *Db) SelectReadyEntries(ctx context.Context, scope Scope, input wire.Selection) ([]LibraryEntry, error) {
	if input.Filter != nil {
		grouped, err := d.LibraryGroupedSelection(ctx, scope, input, true)
		if err != nil {
			return nil, err
		}
		entries := make([]LibraryEntry, len(grouped))
		for i, g := range grouped {
			entries[i] = g.LibraryEntry
		}
		return entries, nil
	}
	return d.LibrarySelection(ctx, scope, input, true)
}

// PackageVersions returns all visible ready versions belonging to the same app group as id.
func (d *Db) PackageVersions(ctx context.Context, scope Scope, mine bool, id string) ([]wire.LibraryVersion, error) {
	var groupKey string
	groupSql, groupArgs := d.groupKeyExpr("")
	readyWhere, readyArgs := scope.readyFilter(false)
	if err := d.conn.QueryRowContext(ctx, "SELECT "+groupSql+" FROM ready_packages "+readyWhere+" AND id=?", slices.Concat(groupArgs, readyArgs, []any{id})...).Scan(&groupKey); err != nil {
		return nil, found(err)
	}
	list := func(onlyMine bool) ([]wire.LibraryVersion, error) {
		listWhere, listArgs := scope.readyFilter(onlyMine)
		query := `WITH matched AS (
  SELECT id,name,bundle,shown_version,minimum_os,released_at,size,created_at,version_id,source,source_store,
   ` + scope.packageIconSql("ready_packages") + ` AS icon,account_id,
   (` + blobDedupKeySql + `) AS dedup_key
  FROM ready_packages ` + listWhere + ` AND (` + groupSql + `)=?
 ),
 deduped AS (
  SELECT id,name,bundle,shown_version,minimum_os,released_at,size,version_id,source,source_store,icon,account_id,
   MAX(created_at) OVER (PARTITION BY dedup_key) AS max_created_at,
   ROW_NUMBER() OVER (PARTITION BY dedup_key ORDER BY (id=?) DESC, (account_id=?) DESC, ` + versionOrderSql + `) AS blob_rn
  FROM matched
 )
 SELECT id,name,bundle,shown_version,minimum_os,released_at,size,created_at,source,source_store,icon,account_id
 FROM (SELECT id,name,bundle,shown_version,minimum_os,released_at,size,version_id,max_created_at AS created_at,source,source_store,icon,account_id FROM deduped WHERE blob_rn=1)
 ORDER BY ` + versionOrderSql
		allArgs := slices.Concat(listArgs, groupArgs, []any{groupKey, id, scope.Owner})
		return collect(ctx, d.conn, func(row scanner) (wire.LibraryVersion, error) {
			var v wire.LibraryVersion
			var owner string
			err := row.Scan(&v.Id, &v.Name, &v.Bundle, &v.Version, &v.MinimumOs, &v.ReleasedAt, &v.Size, &v.CreatedAt, &v.Source, &v.SourceStore, &v.Icon, &owner)
			v.CanManage = scope.Owns(owner)
			return v, err
		}, query, allArgs...)
	}
	versions, err := list(mine)
	if err == nil && mine && !slices.ContainsFunc(versions, func(v wire.LibraryVersion) bool { return v.Id == id }) {
		// Fall back to full scope if caller opened a shared package directly while mine=true.
		versions, err = list(false)
	}
	if err != nil {
		return nil, err
	}
	if versions == nil {
		versions = []wire.LibraryVersion{}
	}
	return versions, nil
}

// LibraryVersionGroups returns all visible ready versions for the app groups named by ids,
// preserving the input ID order and deduplicating repeated groups.
func (d *Db) LibraryVersionGroups(ctx context.Context, scope Scope, mine bool, ids []string) ([]wire.LibraryVersionGroup, error) {
	groupSql, groupArgs := d.groupKeyExpr("")
	readyWhere, readyArgs := scope.readyFilter(false)
	idsJson := jsonArray[string](ids)
	type resolvedTarget struct {
		id, groupKey string
	}
	targets, err := collect(ctx, d.conn, func(row scanner) (resolvedTarget, error) {
		var t resolvedTarget
		return t, row.Scan(&t.id, &t.groupKey)
	}, "SELECT id,("+groupSql+") FROM ready_packages "+readyWhere+" AND id IN (SELECT value FROM json_each(?))", slices.Concat(groupArgs, readyArgs, []any{idsJson})...)
	if err != nil {
		return nil, err
	}
	if len(targets) != len(ids) {
		return nil, fault.NotFound
	}
	groupById := make(map[string]string, len(targets))
	seenGroups := make(map[string]bool, len(targets))
	groupOrder := make([]string, 0, len(targets))
	groupKeys := make([]string, 0, len(targets))
	for _, t := range targets {
		groupById[t.id] = t.groupKey
	}
	for _, id := range ids {
		gk := groupById[id]
		if !seenGroups[gk] {
			seenGroups[gk] = true
			groupOrder = append(groupOrder, id)
			groupKeys = append(groupKeys, gk)
		}
	}

	displayNameSql, nameArgs := d.packageDisplayNameExpr("", scopeBundleMeta(scope))
	prodIdSql, prodArgs := d.storeProductIdExpr("")
	grouped := make(map[string]*wire.LibraryVersionGroup, len(groupKeys))
	loadRows := func(onlyMine bool, keys []string) error {
		listWhere, listArgs := scope.readyFilter(onlyMine)
		query := `WITH matched AS (
  SELECT id,(` + displayNameSql + `) AS display_name,name,bundle,shown_version,minimum_os,released_at,size,created_at,version_id,account_id,source,source_store,(` + prodIdSql + `) AS product_id,(` + groupSql + `) AS group_key,
   ` + scope.packageIconSql("ready_packages") + ` AS icon,(` + blobDedupKeySql + `) AS dedup_key
  FROM ready_packages ` + listWhere + ` AND (` + groupSql + `) IN (SELECT value FROM json_each(?))
 ),
 deduped AS (
  SELECT id,display_name,name,bundle,shown_version,minimum_os,released_at,size,version_id,account_id,source,source_store,product_id,group_key,icon,
   MAX(created_at) OVER (PARTITION BY group_key, dedup_key) AS max_created_at,
   ROW_NUMBER() OVER (PARTITION BY group_key, dedup_key ORDER BY (account_id=?) DESC, (id IN (SELECT value FROM json_each(?))) DESC, ` + versionOrderSql + `) AS blob_rn
  FROM matched
 )
 SELECT id,display_name,name,bundle,shown_version,minimum_os,released_at,size,created_at,account_id,source,source_store,product_id,group_key,icon
 FROM (SELECT id,display_name,name,bundle,shown_version,minimum_os,released_at,size,version_id,max_created_at AS created_at,account_id,source,source_store,product_id,group_key,icon FROM deduped WHERE blob_rn=1)
 ORDER BY ` + versionOrderSql
		allArgs := slices.Concat(nameArgs, prodArgs, groupArgs, listArgs, groupArgs, []any{jsonArray[string](keys), scope.Owner, idsJson})

		type versionRow struct {
			groupKey    string
			displayName string
			productId   string
			icon        string
			version     wire.LibraryVersion
		}
		rows, err := collect(ctx, d.conn, func(row scanner) (versionRow, error) {
			var vr versionRow
			var owner string
			err := row.Scan(&vr.version.Id, &vr.displayName, &vr.version.Name, &vr.version.Bundle, &vr.version.Version, &vr.version.MinimumOs, &vr.version.ReleasedAt,
				&vr.version.Size, &vr.version.CreatedAt, &owner, &vr.version.Source, &vr.version.SourceStore, &vr.productId, &vr.groupKey, &vr.icon)
			vr.version.CanManage = scope.Owns(owner)
			vr.version.Icon = vr.icon
			return vr, err
		}, query, allArgs...)
		if err != nil {
			return err
		}
		for _, r := range rows {
			g, ok := grouped[r.groupKey]
			if !ok {
				gIcon := r.icon
				if r.productId != "" {
					gIcon = ""
				}
				g = &wire.LibraryVersionGroup{ProductId: r.productId, Name: r.displayName, Icon: gIcon, Versions: []wire.LibraryVersion{}}
				grouped[r.groupKey] = g
			}
			if g.ProductId == "" && g.Icon == "" && r.icon != "" {
				g.Icon = r.icon
			}
			g.Versions = append(g.Versions, r.version)
		}
		return nil
	}

	if err := loadRows(mine, groupKeys); err != nil {
		return nil, err
	}
	if mine {
		var missing []string
		for _, gk := range groupKeys {
			if _, ok := grouped[gk]; !ok {
				missing = append(missing, gk)
			}
		}
		if len(missing) > 0 {
			if err := loadRows(false, missing); err != nil {
				return nil, err
			}
		}
	}
	result := make([]wire.LibraryVersionGroup, 0, len(groupOrder))
	for _, id := range groupOrder {
		gk := groupById[id]
		if g, ok := grouped[gk]; ok {
			g.Id = id
			result = append(result, *g)
		}
	}
	return result, nil
}

type ExportRecord struct {
	Id, Name, ProductName, CustomName, Version, Icon string
	Source                                           wire.PackageSource
	SourceStore                                      string
	Bundle                                           string
	BlobSha256                                       string
	AppId                                            int64
}

func (d *Db) ExportRecords(ctx context.Context, scope Scope, ids []string) ([]ExportRecord, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	sub, subArgs := storeBundleSubquery("ready_packages", "sb", "CASE WHEN sb.product_id!='' AND sb.display_name!='' THEN sb.display_name ELSE '' END", d.fallbackStore())
	customExpr, customArgs := d.bundleCustomNameExpr("ready_packages", scopeBundleMeta(scope))
	query := "SELECT id,app_id,name,shown_version,source,source_store,bundle,blob_sha256," +
		"COALESCE((SELECT icon FROM app_assets a WHERE a.account_id=ready_packages.account_id AND a.app_id=ready_packages.app_id),'')," +
		"CASE WHEN bundle!='' THEN COALESCE(" + sub + ",'') ELSE '' END," +
		customExpr + " " +
		"FROM ready_packages WHERE id IN (SELECT value FROM json_each(?)) ORDER BY id"
	return collect(ctx, d.conn, func(row scanner) (ExportRecord, error) {
		var r ExportRecord
		return r, row.Scan(&r.Id, &r.AppId, &r.Name, &r.Version, &r.Source, &r.SourceStore, &r.Bundle, &r.BlobSha256, &r.Icon, &r.ProductName, &r.CustomName)
	}, query, slices.Concat(subArgs, customArgs, []any{jsonArray[string](ids)})...)
}

type PackageBlobRef struct {
	Id, BlobSha256 string
}

func (d *Db) PackageBlobs(ctx context.Context, ids []string) ([]PackageBlobRef, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	return collect(ctx, d.conn, func(row scanner) (PackageBlobRef, error) {
		var r PackageBlobRef
		return r, row.Scan(&r.Id, &r.BlobSha256)
	}, "SELECT id,blob_sha256 FROM ready_packages WHERE id IN (SELECT value FROM json_each(?)) ORDER BY id", jsonArray[string](ids))
}

type stagedFile struct {
	orig, staged string
}

func stageDeleteFile(path, nonce string, moved *[]stagedFile) error {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() && info.Mode()&os.ModeSymlink == 0 {
		return fault.StorageFailed
	}
	staged := path + "." + nonce + ".delete"
	if err = os.Rename(path, staged); err != nil {
		return err
	}
	*moved = append(*moved, stagedFile{orig: path, staged: staged})
	return nil
}

func finishStagedDeletes(moved []stagedFile, err error) error {
	if err != nil {
		for _, m := range moved {
			err = errors.Join(err, os.Rename(m.staged, m.orig))
		}
		return err
	}
	for _, m := range moved {
		if removeErr := os.Remove(m.staged); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
			err = errors.Join(err, removeErr)
		}
	}
	return err
}

// ExpandReadyBlobDuplicates expands explicit ready IDs to all deletable ready_packages rows
// sharing the same (group_key, blob_sha256) so removing a deduplicated entry frees all matching references.
func (d *Db) ExpandReadyBlobDuplicates(ctx context.Context, scope Scope, ids []string) ([]string, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	readyWhere, readyArgs := scope.readyFilter(false)
	groupTargetSql, groupTargetArgs := d.groupKeyExpr("")
	groupRowSql, groupRowArgs := d.groupKeyExpr("r")
	ownerWhere := "WHERE 1=1"
	var ownerArgs []any
	if !scope.ManagesAll() {
		ownerWhere = "WHERE r.account_id=?"
		ownerArgs = []any{scope.Owner}
	}
	query := `WITH targets AS (
  SELECT id,(` + groupTargetSql + `) AS group_key,blob_sha256
  FROM ready_packages ` + readyWhere + ` AND id IN (SELECT value FROM json_each(?))
 )
 SELECT DISTINCT r.id FROM ready_packages r ` + ownerWhere + `
 AND (r.id IN (SELECT id FROM targets)
  OR (r.blob_sha256!='' AND EXISTS(SELECT 1 FROM targets t WHERE t.blob_sha256=r.blob_sha256 AND t.group_key=(` + groupRowSql + `))))
 ORDER BY r.id`
	allArgs := slices.Concat(groupTargetArgs, readyArgs, []any{jsonArray[string](ids)}, ownerArgs, groupRowArgs)
	return collect(ctx, d.conn, value[string], query, allArgs...)
}

// DeletePackages removes published files unless a hosting session includes one of them.
// Content-addressed blobs are deleted only after the last package row referencing them is removed.
// When stopHostings is true, hosting sessions owned within hostingScope that reference these
// packages are stopped atomically in the same transaction before file removal.
func (d *Db) DeletePackages(ctx context.Context, hostingScope Scope, ids []string, stopHostings bool) error {
	var moved []stagedFile
	idsJson := jsonArray[string](ids)
	nonce := NewId()
	err := d.tx(ctx, func(tx *sql.Tx) error {
		if stopHostings {
			if hostingScope.Public && !hostingScope.Service {
				foreign, err := exists(ctx, tx, "SELECT 1 FROM hosting_packages hp JOIN hostings h ON h.id=hp.hosting_id WHERE hp.package_id IN (SELECT value FROM json_each(?)) AND h.owner_id!=?", idsJson, hostingScope.Owner)
				if err != nil {
					return err
				}
				if foreign {
					return fault.ReadOnly
				}
			}
			if _, err := tx.ExecContext(ctx, "DELETE FROM hostings WHERE id IN (SELECT DISTINCT hosting_id FROM hosting_packages WHERE package_id IN (SELECT value FROM json_each(?)))", idsJson); err != nil {
				return err
			}
		} else {
			hosted, err := exists(ctx, tx, "SELECT 1 FROM hosting_packages WHERE package_id IN (SELECT value FROM json_each(?))", idsJson)
			if err != nil {
				return err
			}
			if hosted {
				return fault.HostedFiles
			}
		}
		refs, err := collect(ctx, tx, func(row scanner) (PackageBlobRef, error) {
			var r PackageBlobRef
			return r, row.Scan(&r.Id, &r.BlobSha256)
		}, "SELECT id,blob_sha256 FROM packages WHERE id IN (SELECT value FROM json_each(?)) AND size IS NOT NULL ORDER BY id", idsJson)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM packages WHERE id IN (SELECT value FROM json_each(?)) AND size IS NOT NULL", idsJson); err != nil {
			return err
		}
		seenBlobs := make(map[string]bool, len(refs))
		for _, ref := range refs {
			if ref.BlobSha256 != "" {
				if seenBlobs[ref.BlobSha256] {
					continue
				}
				seenBlobs[ref.BlobSha256] = true
			}
			if err := d.stageOrphanBlobTx(ctx, tx, ref.BlobSha256, "", ref.Id, nonce, &moved); err != nil {
				return err
			}
		}
		return nil
	})
	return finishStagedDeletes(moved, err)
}

func (d *Db) PackageExists(ctx context.Context, id string) (bool, error) {
	return exists(ctx, d.conn, "SELECT 1 FROM packages WHERE id=?", id)
}

type PackageDetailRow struct {
	Id          string
	Owner       string
	AppId       string
	Source      wire.PackageSource
	SourceStore string
	ProductId   string
	Name        string
	CustomName  string
	Bundle      string
	Version     string
	MinimumOs   string
	ReleasedAt  string
	BlobSha256  string
	Size        int64
	CreatedAt   string
	Status      wire.DownloadStatus
	CanManage   bool
	CanRename   bool
}

func (d *Db) PackageDetailRecord(ctx context.Context, scope Scope, id string) (PackageDetailRow, error) {
	where, args := scope.libraryFilter(false)
	where += " AND id=?"
	args = append(args, id)
	prodExpr, prodArgs := d.storeProductIdFor("COALESCE(r.source_store,'')", "r.bundle")
	customExpr, customArgs := d.bundleCustomNameFor("COALESCE(r.source_store,'')", "r.bundle", scopeBundleMeta(scope))
	var row PackageDetailRow
	err := d.conn.QueryRowContext(ctx,
		`SELECT l.id,l.account_id,l.app_id,l.source,
  COALESCE(r.source_store,''),
  l.name,
  COALESCE(r.bundle,''),
  l.version,l.minimum_os,
  COALESCE(r.released_at,''),
  l.blob_sha256,
  COALESCE(l.size,0),l.created_at,l.status,
  `+prodExpr+`,
  `+customExpr+`
 FROM (SELECT id,account_id,app_id,source,name,version,minimum_os,size,created_at,status,blob_sha256 FROM library `+where+`) l
 LEFT JOIN ready_packages r ON r.id=l.id`, slices.Concat(prodArgs, customArgs, args)...).Scan(
		&row.Id, &row.Owner, &row.AppId, &row.Source, &row.SourceStore, &row.Name, &row.Bundle,
		&row.Version, &row.MinimumOs, &row.ReleasedAt, &row.BlobSha256, &row.Size, &row.CreatedAt, &row.Status, &row.ProductId, &row.CustomName,
	)
	if err != nil {
		return PackageDetailRow{}, found(err)
	}
	row.CanManage = scope.Owns(row.Owner)
	row.CanRename = scope.CanRename() && row.ProductId == "" && row.Bundle != ""
	return row, nil
}

// ReadyPackages returns every ungrouped finished package visible to scope, ordered for store-admin selection.
func (d *Db) ReadyPackages(ctx context.Context, scope Scope, search string, limit int) ([]wire.LibraryItem, error) {
	where, args := scope.readyFilter(false)
	where, args = searchFilter(packageSearch, where, args, search)
	if limit <= 0 {
		limit = 1_000
	}
	args = append(args, limit)
	query := "SELECT id,app_id,name,shown_version,minimum_os,released_at,size,created_at,source," +
		scope.packageIconSql("ready_packages") + " " +
		"FROM ready_packages " + where +
		" ORDER BY created_at DESC, id DESC LIMIT ?"
	return collect(ctx, d.conn, func(row scanner) (wire.LibraryItem, error) {
		var item wire.LibraryItem
		err := row.Scan(
			&item.Id, &item.AppId, &item.Name, &item.Version, &item.MinimumOs,
			&item.ReleasedAt, &item.Size, &item.CreatedAt, &item.Source, &item.Icon,
		)
		item.VersionCount = 1
		item.Status = wire.Done
		item.Received = item.Size
		item.Total = item.Size
		item.CanManage = true
		return item, err
	}, query, args...)
}

// StoreLibraryEntry summarizes one ready package for store in-library matching.
type StoreLibraryEntry struct {
	Bundle       string
	ShownVersion string
	Version      string
	CdHash       string
}

// StoreLibrarySnapshot returns ready package metadata visible to scope for matching store entries.
func (d *Db) StoreLibrarySnapshot(ctx context.Context, scope Scope) ([]StoreLibraryEntry, error) {
	where, args := scope.readyFilter(false)
	where += " AND bundle!=''"
	return collect(ctx, d.conn, func(row scanner) (StoreLibraryEntry, error) {
		var e StoreLibraryEntry
		return e, row.Scan(&e.Bundle, &e.ShownVersion, &e.Version, &e.CdHash)
	}, "SELECT bundle,shown_version,version,cd_hash FROM ready_packages "+where, args...)
}

func placeBlobFile(tempPath, newPath string, newSize int64) (created, reused bool, err error) {
	if info, statErr := os.Stat(newPath); statErr == nil && info.Mode().IsRegular() && info.Size() == newSize {
		return false, true, nil
	}
	if err := os.Rename(tempPath, newPath); err != nil {
		return false, false, err
	}
	return true, false, nil
}

func (d *Db) stageOrphanBlobTx(ctx context.Context, tx *sql.Tx, oldBlobSha256, newSha256, legacyId, nonce string, moved *[]stagedFile) error {
	switch {
	case oldBlobSha256 == "":
		if legacyId == "" {
			return nil
		}
		return stageDeleteFile(d.PackagePath(legacyId), nonce, moved)
	case oldBlobSha256 != newSha256:
		stillUsed, err := exists(ctx, tx, "SELECT 1 FROM packages WHERE blob_sha256=? AND blob_sha256!=''", oldBlobSha256)
		if err != nil {
			return err
		}
		if !stillUsed {
			return stageDeleteFile(d.BlobPath(oldBlobSha256), nonce, moved)
		}
	}
	return nil
}

func (d *Db) replaceBlob(ctx context.Context, tempPath, newSha256 string, newSize int64, applyTx func(tx *sql.Tx, newSha256 string) (oldBlobSha256, legacyId string, err error)) error {
	newSha256 = strings.ToLower(strings.TrimSpace(newSha256))
	newPath := d.BlobPath(newSha256)
	nonce := NewId()
	var moved []stagedFile
	created, reused := false, false
	err := d.tx(ctx, func(tx *sql.Tx) error {
		oldBlobSha256, legacyId, err := applyTx(tx, newSha256)
		if err != nil {
			return err
		}
		created, reused, err = placeBlobFile(tempPath, newPath, newSize)
		if err != nil {
			return err
		}
		return d.stageOrphanBlobTx(ctx, tx, oldBlobSha256, newSha256, legacyId, nonce, &moved)
	})
	if err != nil && created {
		if removeErr := os.Remove(newPath); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
			err = errors.Join(err, removeErr)
		}
	}
	err = finishStagedDeletes(moved, err)
	if err == nil && reused {
		_ = os.Remove(tempPath)
	}
	return err
}

// ReplacePackageBlob switches package id to tempPath/newSha256 atomically using copy-on-write,
// optionally snapshotting origSinfs for active hosting sessions in the same transaction and staging the old file for removal when unreferenced.
func (d *Db) ReplacePackageBlob(ctx context.Context, id, tempPath, newSha256 string, newSize int64, cdHash string, cacheTrusted *bool, origSinfs map[string][]byte) error {
	return d.replaceBlob(ctx, tempPath, newSha256, newSize, func(tx *sql.Tx, newSha256 string) (string, string, error) {
		var oldBlobSha256 string
		if err := tx.QueryRowContext(ctx, "SELECT blob_sha256 FROM packages WHERE id=? AND size IS NOT NULL", id).Scan(&oldBlobSha256); err != nil {
			return "", "", found(err)
		}
		if len(origSinfs) > 0 {
			missingHostings, err := collect(ctx, tx, value[string],
				"SELECT hp.hosting_id FROM hosting_packages hp WHERE hp.package_id=? AND NOT EXISTS (SELECT 1 FROM hosting_package_sinfs s WHERE s.hosting_id=hp.hosting_id AND s.package_id=hp.package_id) ORDER BY hp.hosting_id", id)
			if err != nil {
				return "", "", err
			}
			for _, hostingId := range missingHostings {
				if err := saveHostingSinfsTx(ctx, tx, hostingId, id, origSinfs); err != nil {
					return "", "", err
				}
			}
		}
		setTrusted := cacheTrusted != nil
		trustedVal := 0
		if setTrusted {
			trustedVal = boolInt(*cacheTrusted)
		}
		if _, err := tx.ExecContext(ctx,
			"UPDATE packages SET blob_sha256=?,size=?,cd_hash=CASE WHEN ?!='' THEN ? ELSE cd_hash END,cache_trusted=CASE WHEN ? THEN ? ELSE cache_trusted END WHERE id=? AND size IS NOT NULL",
			newSha256, newSize, cdHash, cdHash, setTrusted, trustedVal, id); err != nil {
			return "", "", err
		}
		return oldBlobSha256, id, nil
	})
}

// ReplaceNormalizedBlob switches either every package referencing oldBlobSha256 or a legacy package id
// to the normalized blob at tempPath/newSha256 atomically using copy-on-write.
func (d *Db) ReplaceNormalizedBlob(ctx context.Context, oldBlobSha256, legacyId, tempPath, newSha256 string, newSize int64) error {
	return d.replaceBlob(ctx, tempPath, newSha256, newSize, func(tx *sql.Tx, newSha256 string) (string, string, error) {
		if oldBlobSha256 != "" {
			if _, err := tx.ExecContext(ctx, "UPDATE packages SET blob_sha256=?,size=? WHERE blob_sha256=? AND blob_sha256!='' AND size IS NOT NULL", newSha256, newSize, oldBlobSha256); err != nil {
				return "", "", err
			}
			return oldBlobSha256, "", nil
		}
		n, err := changed(ctx, tx, "UPDATE packages SET blob_sha256=?,size=? WHERE id=? AND size IS NOT NULL", newSha256, newSize, legacyId)
		if err != nil {
			return "", "", err
		}
		if n != 1 {
			return "", "", fault.NotFound
		}
		return "", legacyId, nil
	})
}

// found turns a missing row into the API's not_found code.
func found(err error) error {
	if errors.Is(err, sql.ErrNoRows) {
		return fault.NotFound
	}
	return err
}
