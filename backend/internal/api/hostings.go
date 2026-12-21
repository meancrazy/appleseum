package api

import (
	"cmp"
	"context"
	"net/http"
	"net/url"
	"strings"
	"time"

	applehosting "github.com/hyperion-cs/appleseum/applekit/hosting"
	"github.com/hyperion-cs/appleseum/applekit/ipa"

	"appleseum/backend/internal/db"
	"appleseum/backend/internal/fault"
	"appleseum/backend/internal/hosting"
	"appleseum/backend/internal/rawlog"
	"appleseum/backend/internal/storeclient"
	"appleseum/backend/internal/wire"
)

// describe completes a hosting session for the interface: its installation link, remote QR target, and icon address.
func (a *Server) describe(r *http.Request, item *wire.Hosting) {
	request := hostingRequest(r)
	manifestPath := a.prefixed(hosting.ManifestPath(item.Id))
	item.Url = a.cfg.Install.InstallUrl(request, manifestPath)
	if qrUrl, ok := a.cfg.Install.RemoteInstallUrl(request, manifestPath); ok {
		item.QrUrl = qrUrl
	}
	item.ResolveWebrtc = a.cfg.Install.WebrtcEnabled() && a.cfg.Install.SameDevice(request)
	item.Icon = a.iconUrl(item.Icon)
}

func (a *Server) enrichHostings(ctx context.Context, hostings ...*wire.Hosting) error {
	if len(hostings) == 0 {
		return nil
	}
	ids := make([]string, len(hostings))
	for i, h := range hostings {
		h.Items = []wire.HostingItem{}
		ids[i] = h.Id
	}
	pkgMap, err := a.db.HostingPackages(ctx, ids, a.cfg.SharedLibrary)
	if err != nil {
		return err
	}
	for _, h := range hostings {
		rows := pkgMap[h.Id]
		items := make([]wire.HostingItem, 0, len(rows))
		for _, row := range rows {
			bundleIcon := a.iconUrl(row.Icon)
			item := wire.HostingItem{
				Id:         row.Id,
				Name:       cmp.Or(row.DisplayName, row.Name),
				Icon:       bundleIcon,
				BundleName: row.Name,
				BundleIcon: bundleIcon,
				Version:    row.Version,
				MinimumOs:  row.MinimumOs,
				ReleasedAt: row.ReleasedAt,
			}
			if meta, ok := a.resolveStoreBundle(ctx, row.Source, row.SourceStore, row.Bundle); ok {
				if meta.BundleIcon != "" && item.BundleIcon == "" {
					item.BundleIcon = meta.BundleIcon
				}
				applyStoreProductIdentity(&item.ProductId, &item.Name, &item.Icon, item.Icon, meta)
			}
			items = append(items, item)
		}
		h.Items = items
		if len(items) > 0 {
			if items[0].ProductId != "" {
				h.Name = items[0].Name
				h.Icon = items[0].Icon
			} else if h.Icon == "" && items[0].Icon != "" {
				h.Icon = items[0].Icon
			}
		}
	}
	return nil
}

func (a *Server) preflightHosting(r *http.Request, v visit, input wire.Selection) (wire.HostingPreflight, error) {
	if err := input.For(wire.LibraryTable); err != nil {
		return wire.HostingPreflight{}, err
	}
	a.ensureStoreProjections(r.Context())
	var keys []wire.DrmKeySummary
	if !v.actor.Service {
		list, err := v.space.ListDrmKeys(r.Context())
		if err != nil {
			return wire.HostingPreflight{}, err
		}
		keys = list.Items
	}
	userHex := v.space.CurrentAccountUserHex(r.Context())
	auth, err := v.space.DrmDetailsAuth(r.Context())
	if err != nil {
		return wire.HostingPreflight{}, err
	}
	res, err := a.library.Preflight(r.Context(), v.actor.Scope(), input, auth, keys, userHex)
	if err != nil {
		rawlog.Log("hosting preflight error=%s", rawlog.Error(err))
		return wire.HostingPreflight{}, err
	}
	if a.store != nil && len(res.Items) > 0 {
		ids := make([]string, len(res.Items))
		for i, item := range res.Items {
			ids[i] = item.Id
		}
		if recs, recErr := a.db.ExportRecords(r.Context(), v.actor.Scope(), ids); recErr == nil {
			type preflightMeta struct {
				bundleName string
				meta       storeclient.BundleMetadata
			}
			recById := make(map[string]preflightMeta, len(recs))
			for _, rec := range recs {
				if meta, ok := a.resolveStoreBundle(r.Context(), rec.Source, rec.SourceStore, rec.Bundle); ok {
					recById[rec.Id] = preflightMeta{bundleName: rec.Name, meta: meta}
				}
			}
			for i := range res.Items {
				item := &res.Items[i]
				if patch, ok := recById[item.Id]; ok {
					item.BundleName = patch.bundleName
					applyStoreProductIdentity(&item.ProductId, &item.Name, &item.Icon, item.Icon, patch.meta)
				}
			}
		}
	}
	for i := range res.Items {
		res.Items[i].Icon = a.prefixed(res.Items[i].Icon)
	}
	var openCount, portableCount, boundCount, missingCount, sigWarnCount int
	for _, item := range res.Items {
		switch item.FairPlay {
		case wire.PreflightOpen:
			openCount++
		case wire.PreflightPortable:
			portableCount++
		case wire.PreflightBound:
			boundCount++
		case wire.PreflightMissingLicense:
			missingCount++
		}
		if item.Signature != wire.PreflightSignatureOk {
			sigWarnCount++
		}
	}
	rawlog.Log("hosting preflight items=%d open=%d portable=%d bound=%d missing_license=%d sig_warn=%d keys=%d",
		len(res.Items), openCount, portableCount, boundCount, missingCount, sigWarnCount, len(res.Keys))
	return res, nil
}

func (a *Server) presentHosting(r *http.Request, item *wire.Hosting) error {
	a.describe(r, item)
	return a.enrichHostings(r.Context(), item)
}

func (a *Server) startHosting(r *http.Request, v visit, input wire.HostingRequest) (wire.Hosting, error) {
	if v.actor.Service {
		return wire.Hosting{}, fault.NotFound
	}
	if a.cfg.Install.RequiresCreationManifestHostCheck(hostingRequest(r)) {
		if err := a.verifyManifestHost(r, v); err != nil {
			return wire.Hosting{}, err
		}
	}
	autoStop := true
	if input.AutoStop != nil {
		autoStop = *input.AutoStop
	}
	a.ensureStoreProjections(r.Context())
	if err := a.library.EnsureNormalized(r.Context(), v.actor.Scope(), input.Selection()); err != nil {
		return wire.Hosting{}, err
	}
	defer a.library.LockFilesRead()()
	owner := v.actor.HostingOwner()
	item, err := hosting.Start(r.Context(), a.db, hosting.StartParams{
		LibScope:      v.actor.Scope(),
		HostingScope:  v.actor.HostingScope(),
		Owner:         owner,
		SessionId:     v.space.Id,
		Selection:     input.Selection(),
		AutoStop:      autoStop,
		ReplaceId:     input.ReplaceId,
		ResolveTarget: a.resolveDrmTarget(r, v, input.TargetDsid),
		InspectDetails: func(blobSha256, path string) (ipa.Details, error) {
			bi, err := a.library.InspectBlob(blobSha256, path)
			return bi.Details, err
		},
	})
	rawlog.Log("hosting start count=%d target_selected=%t has_target_account=%t auto_stop=%t error=%s",
		item.Count, input.TargetDsid != "", item.TargetAccount != "", item.AutoStop, rawlog.Error(err))
	if err != nil {
		return wire.Hosting{}, err
	}
	if input.ReplaceId != "" {
		a.forgetHostings(input.ReplaceId)
	}
	a.touchHosting(item.Id, owner.Id, item.AutoStop)
	if err := a.presentHosting(r, &item); err != nil {
		return wire.Hosting{}, err
	}
	return item, nil
}

func (a *Server) updateHosting(r *http.Request, v visit, input wire.HostingUpdateRequest) (wire.Hosting, error) {
	if v.actor.Service {
		return wire.Hosting{}, fault.NotFound
	}
	id := r.PathValue("id")
	if !wire.Uuid(id) {
		return wire.Hosting{}, fault.NotFound
	}
	a.ensureStoreProjections(r.Context())
	if err := a.db.UpdateHostingAutoStop(r.Context(), v.actor.HostingScope(), id, input.AutoStop); err != nil {
		return wire.Hosting{}, err
	}
	a.setHostingAutoStop(id, input.AutoStop)
	item, err := a.db.Hosting(r.Context(), v.actor.HostingScope(), id)
	if err != nil {
		return wire.Hosting{}, err
	}
	if err := a.presentHosting(r, &item); err != nil {
		return wire.Hosting{}, err
	}
	return item, nil
}

// verifyManifestHost checks, when the hosting session is created on the device that
// will install it, that the device can resolve the manifest's host name.
func (a *Server) verifyManifestHost(r *http.Request, v visit) error {
	request := hostingRequest(r)
	if !a.cfg.Install.RequiresManifestHostCheck(request) {
		return nil
	}
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	defer context.AfterFunc(v.space.Context(), cancel)()
	started := time.Now()
	err := a.cfg.Install.VerifyManifestHost(ctx, request, a.cfg.Lookup)
	event := wire.DebugEvent{Source: "Hosting", Method: "DNS", Target: "manifest_dns", Status: http.StatusOK, DurationMs: time.Since(started).Milliseconds(), Detail: "verified"}
	if err != nil {
		event.Status, event.Detail = http.StatusBadGateway, err.Error()
	}
	rawlog.Log("manifest DNS check duration_ms=%d status=%d detail=%s", event.DurationMs, event.Status, event.Detail)
	a.debug.Event(event)
	if err != nil {
		return fault.DeliveryVerificationFailed
	}
	return nil
}

func (a *Server) hostingsPage(r *http.Request, v visit) (wire.HostingPage, error) {
	query, err := a.listQuery(r.URL.Query(), wire.HostingTable)
	if err != nil {
		return wire.HostingPage{}, err
	}
	a.ensureStoreProjections(r.Context())
	page, err := a.db.Hostings(r.Context(), v.actor.HostingScope(), query)
	if err != nil {
		return wire.HostingPage{}, err
	}
	ptrs := make([]*wire.Hosting, len(page.Items))
	for i := range page.Items {
		a.describe(r, &page.Items[i])
		ptrs[i] = &page.Items[i]
	}
	if err := a.enrichHostings(r.Context(), ptrs...); err != nil {
		return wire.HostingPage{}, err
	}
	return page, nil
}

func (a *Server) hosting(r *http.Request, v visit) (wire.Hosting, error) {
	id := r.PathValue("id")
	if !wire.Uuid(id) {
		return wire.Hosting{}, fault.NotFound
	}
	a.ensureStoreProjections(r.Context())
	item, err := a.db.Hosting(r.Context(), v.actor.HostingScope(), id)
	if err == nil {
		if enrichErr := a.presentHosting(r, &item); enrichErr != nil {
			return wire.Hosting{}, enrichErr
		}
	}
	return item, err
}

// selectHostings resolves "select all" of the hosting list.
func (a *Server) selectHostings(r *http.Request, v visit, input wire.Selection) (wire.SelectionResult, error) {
	if err := input.For(wire.HostingTable); err != nil || input.Filter == nil {
		return wire.SelectionResult{}, cmp.Or(err, error(fault.InvalidRequest))
	}
	a.ensureStoreProjections(r.Context())
	ids, err := a.db.SelectHostings(r.Context(), v.actor.HostingScope(), input.Filter.Query)
	return wire.SelectionResult{Ids: ids}, err
}

func (a *Server) stopHostings(r *http.Request, v visit, input wire.Selection) (none, error) {
	if err := input.For(wire.HostingTable); err != nil {
		return none{}, err
	}
	a.ensureStoreProjections(r.Context())
	stopped, err := a.db.StopHostings(r.Context(), v.actor.HostingScope(), input)
	rawlog.Log("hostings stop filter=%t count=%d error=%s", input.Filter != nil, len(input.Ids), rawlog.Error(err))
	if err != nil {
		return none{}, err
	}
	a.forgetHostings(stopped...)
	return none{}, nil
}

func (a *Server) installationProgress(r *http.Request, v visit) (wire.InstallationProgress, error) {
	id, trace := r.PathValue("id"), r.PathValue("trace")
	if !wire.Uuid(id) || !hosting.ValidTrace(trace) {
		return wire.InstallationProgress{}, fault.NotFound
	}
	observe := r.URL.Query().Get("observe") == "1"
	if _, err := a.db.Hosting(r.Context(), v.actor.HostingScope(), id); err != nil {
		if fault.Is(err, fault.NotFound) {
			var (
				snap  wire.InstallationProgress
				owner string
				ok    bool
			)
			if observe {
				snap, owner, ok = a.progress.AutoStoppedHostingSnapshot(id, trace)
			} else {
				snap, owner, ok = a.progress.AutoStoppedSnapshot(id, trace)
			}
			if ok && v.actor.HostingScope().Owns(owner) {
				return snap, nil
			}
		}
		return wire.InstallationProgress{}, err
	}
	if observe {
		return a.progress.ObserveSnapshot(id, trace), nil
	}
	return a.progress.Snapshot(id, trace), nil
}

func (a *Server) matchWebrtcPrepare(r *http.Request) (string, string, bool) {
	if !a.cfg.Install.WebrtcEnabled() {
		return "", "", false
	}
	rest, ok := strings.CutPrefix(r.URL.Path, "/api/hostings/")
	if !ok {
		return "", "", false
	}
	id, ok := strings.CutSuffix(rest, "/prepare")
	if !ok || id == "" || strings.Contains(id, "/") {
		return "", "", false
	}
	hostName, _, validPort := splitHostOptionalPort(r.Host)
	if !validPort {
		return "", "", false
	}
	webrtcHost, valid := applehosting.ValidateWebrtcHost(hostName)
	if !valid {
		return "", "", false
	}
	return id, webrtcHost, true
}

func (a *Server) validLocalOrigin(origin string) bool {
	if origin == "" {
		return false
	}
	u, err := url.Parse(origin)
	if err != nil || u.Scheme != "http" || u.Path != "" || u.RawQuery != "" || u.Fragment != "" || u.User != nil {
		return false
	}
	if !a.allowed(u.Host, false) {
		return false
	}
	return cmp.Or(u.Port(), "80") == cmp.Or(a.cfg.Install.HttpPort, "80")
}

func (a *Server) prepareHostingWebrtc(w http.ResponseWriter, r *http.Request, id, webrtcHost string) {
	r.Pattern = "POST /api/hostings/{id}/prepare"
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if !a.limiter.Allow(Action, addressIdentity(r)) {
		a.fail(w, fault.RateLimited)
		return
	}
	if !wire.Uuid(id) {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "no-store")
	request := hostingRequest(r)
	if !a.cfg.Install.SameDevice(request) {
		rawlog.Log("webrtc prepare rejected reason=peer")
		a.fail(w, errForbidden)
		return
	}
	origin := r.Header.Get("Origin")
	if !a.validLocalOrigin(origin) {
		rawlog.Log("webrtc prepare rejected reason=origin")
		a.fail(w, errForbidden)
		return
	}
	w.Header().Set("Access-Control-Allow-Origin", origin)
	w.Header().Set("Vary", "Origin")
	if _, err := a.db.Hosting(r.Context(), db.Scope{SharedLibrary: a.cfg.SharedLibrary}, id); err != nil {
		a.fail(w, err)
		return
	}
	rawlog.Log("webrtc host verified host=%q", webrtcHost)
	installUrl := a.cfg.Install.InstallUrlForHost(request, a.prefixed(hosting.ManifestPath(id)), webrtcHost)
	writeJson(w, http.StatusOK, wire.HostingPrepared{Url: installUrl})
}

func (a *Server) prepareHosting(r *http.Request, v visit) (wire.HostingPrepared, error) {
	id := r.PathValue("id")
	if !wire.Uuid(id) {
		return wire.HostingPrepared{}, fault.NotFound
	}
	if _, err := a.db.Hosting(r.Context(), v.actor.HostingScope(), id); err != nil {
		return wire.HostingPrepared{}, err
	}
	request := hostingRequest(r)
	manifestPath := a.prefixed(hosting.ManifestPath(id))
	if !a.cfg.Install.WebrtcEnabled() || !a.cfg.Install.SameDevice(request) {
		return wire.HostingPrepared{Url: a.cfg.Install.InstallUrl(request, manifestPath)}, nil
	}
	if a.cfg.Install.NipFallbackAllowed() {
		rawlog.Log("webrtc host unavailable; falling back to nip")
		if err := a.verifyManifestHost(r, v); err != nil {
			return wire.HostingPrepared{}, err
		}
		return wire.HostingPrepared{Url: a.cfg.Install.InstallUrl(request, manifestPath)}, nil
	}
	rawlog.Log("webrtc host unavailable; no fallback")
	return wire.HostingPrepared{}, fault.DeliveryVerificationFailed
}
