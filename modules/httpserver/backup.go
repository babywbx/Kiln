//go:build !lite

package httpserver

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/babywbx/kiln/modules/admintoken"
	"github.com/babywbx/kiln/modules/apperr"
	"github.com/babywbx/kiln/modules/catalog"
	"github.com/babywbx/kiln/modules/config"
	"github.com/babywbx/kiln/modules/epg"
	"github.com/babywbx/kiln/modules/proxyegress"
	"github.com/babywbx/kiln/modules/store"
	"github.com/babywbx/kiln/modules/version"
)

const (
	backupBundleKind      = "configuration-backup"
	backupBundleVersion   = 1
	maxBackupRestoreBytes = 32 << 20
)

type setChannelsRunModeRequest struct {
	Mode       string    `json:"mode"`
	ChannelIDs *[]string `json:"channel_ids,omitempty"`
	Group      *string   `json:"group,omitempty"`
}

func (s *Server) handleAdminSetChannelsRunMode(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdmin(w, r) {
		return
	}
	if s.deps.Store == nil {
		writeAppErr(w, apperr.New(apperr.CodeInternal, http.StatusInternalServerError, "store unavailable"))
		return
	}
	var req setChannelsRunModeRequest
	dec := json.NewDecoder(io.LimitReader(r.Body, s.deps.Cfg.Security.MaxBodyBytes))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		writeAppErr(w, apperr.New(apperr.CodeInvalid, http.StatusBadRequest, "invalid json"))
		return
	}
	mode, _, _, ok := catalog.ParseRunMode(req.Mode)
	if !ok {
		writeAppErr(w, apperr.New(apperr.CodeInvalid, http.StatusBadRequest, "mode must be ondemand, persistent, or prewarm"))
		return
	}

	var filter store.ChannelRunModeFilter
	if req.ChannelIDs != nil {
		filter.HasIDs = true
		seen := make(map[string]struct{}, len(*req.ChannelIDs))
		for _, raw := range *req.ChannelIDs {
			id := strings.TrimSpace(raw)
			if id == "" {
				continue
			}
			if _, dup := seen[id]; dup {
				continue
			}
			seen[id] = struct{}{}
			filter.ChannelIDs = append(filter.ChannelIDs, id)
		}
		if len(filter.ChannelIDs) == 0 {
			writeAppErr(w, apperr.New(apperr.CodeInvalid, http.StatusBadRequest, "channel_ids must not be empty"))
			return
		}
	}
	if req.Group != nil {
		filter.HasGroup = true
		filter.Group = strings.TrimSpace(*req.Group)
	}

	matched, changedIDs, err := s.deps.Catalog.SetRunMode(mode, filter)
	if err != nil {
		writeAppErr(w, apperr.Internal(err))
		return
	}
	if (filter.HasIDs || filter.HasGroup) && matched == 0 {
		writeAppErr(w, apperr.New(apperr.CodeInvalid, http.StatusBadRequest, "no channels matched run mode selection"))
		return
	}
	if changedIDs == nil {
		changedIDs = []string{}
	}
	if s.deps.Sessions != nil && len(changedIDs) > 0 {
		s.deps.Sessions.ReconcileChannels(changedIDs)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":          true,
		"mode":        mode,
		"matched":     matched,
		"changed":     len(changedIDs),
		"channel_ids": changedIDs,
	})
}

type backupSettingsPayload struct {
	PublicBaseURL          *string `json:"public_base_url,omitempty"`
	AccessLogRetentionDays *string `json:"access_log_retention_days,omitempty"`
	TLSEnabled             *bool   `json:"tls_enabled,omitempty"`
	DefaultKeyResolver     *string `json:"default_key_resolver,omitempty"`
}

type backupProxyPayload struct {
	ID                   string `json:"id"`
	Name                 string `json:"name,omitempty"`
	URL                  string `json:"url"`
	Disabled             bool   `json:"disabled,omitempty"`
	CredentialConfigured bool   `json:"credential_configured,omitempty"`
}

type backupRulePayload struct {
	ID       string `json:"id"`
	Priority int    `json:"priority"`
	Kind     string `json:"kind"`
	Pattern  string `json:"pattern"`
	Proxy    string `json:"proxy"`
	Disabled bool   `json:"disabled,omitempty"`
}

type backupEgressPayload struct {
	Default         string               `json:"default,omitempty"`
	PlaylistPolicy  string               `json:"playlist_policy,omitempty"`
	DockerProxyHost string               `json:"docker_proxy_host,omitempty"`
	Proxies         []backupProxyPayload `json:"proxies,omitempty"`
	Rules           []backupRulePayload  `json:"rules,omitempty"`
}

type backupEPGSourcePayload struct {
	ID       string `json:"id"`
	Name     string `json:"name,omitempty"`
	URL      string `json:"url,omitempty"`
	Timezone string `json:"timezone,omitempty"`
	Proxy    string `json:"proxy,omitempty"`
	Enabled  bool   `json:"enabled"`
	Deleted  bool   `json:"deleted,omitempty"`
}

type configurationBackupBundle struct {
	Kiln            string                   `json:"kiln"`
	Version         int                      `json:"version"`
	ExportedAt      string                   `json:"exported_at,omitempty"`
	ServiceVersion  string                   `json:"service_version,omitempty"`
	RedactedSecrets int                      `json:"redacted_secrets,omitempty"`
	Settings        *backupSettingsPayload   `json:"settings,omitempty"`
	Egress          *backupEgressPayload     `json:"egress,omitempty"`
	Resolvers       []config.ResolverProfile `json:"resolvers,omitempty"`
	EPGSources      []backupEPGSourcePayload `json:"epg_sources,omitempty"`
	Channels        []config.Channel         `json:"channels,omitempty"`
}

type backupSectionCounts struct {
	Created int `json:"created"`
	Updated int `json:"updated"`
	Deleted int `json:"deleted"`
	Total   int `json:"total"`
}

type backupRestoreSummary struct {
	Channels        backupSectionCounts `json:"channels"`
	Resolvers       backupSectionCounts `json:"resolvers"`
	Proxies         backupSectionCounts `json:"proxies"`
	Rules           backupSectionCounts `json:"rules"`
	EPGSources      backupSectionCounts `json:"epg_sources"`
	SettingsChanged int                 `json:"settings_changed"`
}

func maskHeadersCount(headers map[string]string) (map[string]string, int) {
	if len(headers) == 0 {
		return nil, 0
	}
	out := make(map[string]string, len(headers))
	redacted := 0
	for k, v := range headers {
		if sensitiveHeader(k) {
			if strings.TrimSpace(v) != "" {
				redacted++
			}
			out[k] = ""
		} else {
			out[k] = v
		}
	}
	return out, redacted
}

func restoreSensitiveHeaders(incoming, existing map[string]string, sameTarget bool) (map[string]string, int, int) {
	if len(incoming) == 0 {
		return nil, 0, 0
	}
	out := maps.Clone(incoming)
	preserved := 0
	missing := 0
	for k, v := range out {
		if !sensitiveHeader(k) || strings.TrimSpace(v) != "" {
			continue
		}
		if sameTarget && strings.TrimSpace(existing[k]) != "" {
			out[k] = existing[k]
			preserved++
		} else {
			missing++
		}
	}
	return out, preserved, missing
}

func (s *Server) channelOrigin(ch config.Channel) string {
	raw := strings.TrimSpace(ch.SourceURL)
	if s.deps.Catalog != nil {
		if resolved, err := s.deps.Catalog.SourceURL(ch); err == nil && strings.TrimSpace(resolved) != "" {
			raw = strings.TrimSpace(resolved)
		}
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return ""
	}
	return strings.ToLower(u.Scheme) + "://" + strings.ToLower(u.Host)
}

func (s *Server) sameChannelTarget(next, prev config.Channel) bool {
	origin := s.channelOrigin(next)
	return origin != "" && origin == s.channelOrigin(prev)
}

func preserveProxyURLCredentials(incomingURL string, credConfigured bool, existing *store.ProxyProfileRow) (string, int, int) {
	target, err := url.Parse(strings.TrimSpace(incomingURL))
	if err != nil || target.User != nil {
		return strings.TrimSpace(incomingURL), 0, 0
	}
	if existing != nil {
		prev, pErr := url.Parse(existing.URL)
		if pErr == nil && prev.User != nil && strings.EqualFold(prev.Scheme, target.Scheme) && strings.EqualFold(prev.Host, target.Host) {
			target.User = prev.User
			return target.String(), 1, 0
		}
	}
	if credConfigured {
		return strings.TrimSpace(incomingURL), 0, 1
	}
	return strings.TrimSpace(incomingURL), 0, 0
}

func (s *Server) handleAdminExportBackup(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdmin(w, r) {
		return
	}
	if s.deps.Store == nil {
		writeAppErr(w, apperr.New(apperr.CodeInternal, http.StatusInternalServerError, "store unavailable"))
		return
	}

	rtSnap, err := s.deps.Store.GetRuntimeSettingsSnapshot()
	if err != nil {
		writeAppErr(w, apperr.Internal(err))
		return
	}
	tlsEnabled, err := s.tlsEnabled()
	if err != nil {
		writeAppErr(w, apperr.Internal(err))
		return
	}
	egSnap, err := s.deps.Store.GetEgressSnapshot()
	if err != nil {
		writeAppErr(w, apperr.Internal(err))
		return
	}
	resolvers, err := s.deps.Store.ListResolverProfiles()
	if err != nil {
		writeAppErr(w, apperr.Internal(err))
		return
	}
	epgRows, err := s.deps.Store.ListEPGSources()
	if err != nil {
		writeAppErr(w, apperr.Internal(err))
		return
	}
	channelRows, err := s.deps.Store.ListChannelRows(true)
	if err != nil {
		writeAppErr(w, apperr.Internal(err))
		return
	}

	redacted := 0
	publicBase := s.deps.Catalog.PublicBase()
	retention := firstNonEmpty(rtSnap.Values["access_log_retention_days"], "30")
	defKeyRes := s.currentDefaultKeyResolver()

	proxies := make([]backupProxyPayload, 0, len(egSnap.Profiles))
	for _, p := range egSnap.Profiles {
		safeURL := p.URL
		cred := false
		if parsed, pErr := url.Parse(p.URL); pErr == nil && parsed != nil && parsed.User != nil {
			cred = true
			redacted++
			parsed.User = nil
			safeURL = parsed.String()
		}
		proxies = append(proxies, backupProxyPayload{
			ID:                   p.ID,
			Name:                 p.Name,
			URL:                  safeURL,
			Disabled:             p.Disabled,
			CredentialConfigured: cred,
		})
	}
	rules := make([]backupRulePayload, 0, len(egSnap.Rules))
	for _, rule := range egSnap.Rules {
		rules = append(rules, backupRulePayload{
			ID:       rule.ID,
			Priority: rule.Priority,
			Kind:     rule.Kind,
			Pattern:  rule.Pattern,
			Proxy:    rule.ProxyID,
			Disabled: rule.Disabled,
		})
	}

	outResolvers := make([]config.ResolverProfile, 0, len(resolvers))
	for _, res := range resolvers {
		res = config.NormalizeResolverProfile(res)
		var count int
		res.Headers, count = maskHeadersCount(res.Headers)
		redacted += count
		outResolvers = append(outResolvers, res)
	}

	outEPG := make([]backupEPGSourcePayload, 0, len(epgRows))
	for _, row := range epgRows {
		outEPG = append(outEPG, backupEPGSourcePayload{
			ID:       row.ID,
			Name:     row.Name,
			URL:      row.URL,
			Timezone: row.Timezone,
			Proxy:    row.Proxy,
			Enabled:  row.Enabled,
			Deleted:  row.Deleted,
		})
	}

	outChannels := make([]config.Channel, 0, len(channelRows))
	for _, row := range channelRows {
		ch := row.Channel
		var count int
		ch.Headers, count = maskHeadersCount(ch.Headers)
		redacted += count
		outChannels = append(outChannels, ch)
	}

	bundle := configurationBackupBundle{
		Kiln:            backupBundleKind,
		Version:         backupBundleVersion,
		ExportedAt:      time.Now().UTC().Format(time.RFC3339),
		ServiceVersion:  version.Version,
		RedactedSecrets: redacted,
		Settings: &backupSettingsPayload{
			PublicBaseURL:          &publicBase,
			AccessLogRetentionDays: &retention,
			TLSEnabled:             &tlsEnabled,
			DefaultKeyResolver:     &defKeyRes,
		},
		Egress: &backupEgressPayload{
			Default:         firstNonEmpty(egSnap.Default, s.deps.Cfg.Egress.Default, proxyegress.Direct),
			PlaylistPolicy:  firstNonEmpty(egSnap.PlaylistPolicy, s.deps.Cfg.Egress.PlaylistPolicy, string(proxyegress.PolicyRewrite)),
			DockerProxyHost: firstNonEmpty(egSnap.DockerProxyHost, s.deps.Cfg.Egress.DockerProxyHost, "host.docker.internal"),
			Proxies:         proxies,
			Rules:           rules,
		},
		Resolvers:  outResolvers,
		EPGSources: outEPG,
		Channels:   outChannels,
	}

	encoded, err := json.MarshalIndent(bundle, "", "  ")
	if err != nil {
		writeAppErr(w, apperr.Internal(err))
		return
	}
	encoded = append(encoded, '\n')
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="kiln-backup.json"`)
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(encoded)
	s.deps.Observe.AddBytesOut(int64(len(encoded)))
}

type restoreOutcome struct {
	plan               store.ConfigurationBackupPlan
	summary            backupRestoreSummary
	affectedChannels   []string
	changedResolvers   map[string]struct{}
	preservedSecrets   int
	missingSecrets     int
	tlsRestartRequired bool
	epgSoftDeletes     int
	warnings           []string
}

type restoreBackupRequest struct {
	Bundle configurationBackupBundle `json:"bundle"`
	Mode   string                    `json:"mode"`
	Apply  bool                      `json:"apply"`
}

func (s *Server) handleAdminRestoreBackup(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdmin(w, r) {
		return
	}
	if s.deps.Store == nil {
		writeAppErr(w, apperr.New(apperr.CodeInternal, http.StatusInternalServerError, "store unavailable"))
		return
	}
	limit := max(s.deps.Cfg.Security.MaxBodyBytes*16, int64(maxBackupRestoreBytes))
	raw, err := io.ReadAll(io.LimitReader(r.Body, limit+1))
	if err != nil {
		writeAppErr(w, apperr.New(apperr.CodeInvalid, http.StatusBadRequest, "invalid backup restore request"))
		return
	}
	if int64(len(raw)) > limit {
		writeAppErr(w, apperr.New(apperr.CodeInvalid, http.StatusRequestEntityTooLarge, fmt.Sprintf("backup exceeds the %d MiB restore limit", limit>>20)))
		return
	}
	var req restoreBackupRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		writeAppErr(w, apperr.New(apperr.CodeInvalid, http.StatusBadRequest, "invalid backup restore request"))
		return
	}
	mode := strings.ToLower(strings.TrimSpace(req.Mode))
	if mode == "" {
		mode = "merge"
	}
	if mode != "merge" && mode != "replace" {
		writeAppErr(w, apperr.New(apperr.CodeInvalid, http.StatusBadRequest, "mode must be merge or replace"))
		return
	}
	p := principalFrom(r)
	canDelete := p.Kind != "api_token" || slices.Contains(p.Scopes, string(admintoken.ScopeDelete))
	if mode == "replace" && !canDelete {
		writeAppErr(w, apperr.New(apperr.CodeForbidden, http.StatusForbidden, "replace restore requires delete permission"))
		return
	}
	if req.Bundle.Kiln != backupBundleKind || req.Bundle.Version != backupBundleVersion {
		writeAppErr(w, apperr.New(apperr.CodeInvalid, http.StatusBadRequest, "unsupported backup format or version"))
		return
	}

	fingerprint, err := s.deps.Store.ConfigurationFingerprint()
	if err != nil {
		writeAppErr(w, apperr.Internal(err))
		return
	}
	outcome, err := s.planConfigurationRestore(req.Bundle, mode)
	if err != nil {
		writeAppErr(w, err)
		return
	}
	if !canDelete && outcome.epgSoftDeletes > 0 {
		writeAppErr(w, apperr.New(apperr.CodeForbidden, http.StatusForbidden, "deleting EPG sources requires delete permission"))
		return
	}
	outcome.plan.ExpectedFingerprint = fingerprint

	var reloadErrors []string
	if req.Apply {
		if err := s.deps.Store.ApplyConfigurationBackup(outcome.plan); err != nil {
			if errors.Is(err, store.ErrRevisionConflict) {
				writeAppErr(w, apperr.New(apperr.CodeConflict, http.StatusConflict, "configuration changed during restore; preview the backup again"))
				return
			}
			writeAppErr(w, apperr.Internal(err))
			return
		}
		if err := s.reloadEgressFromStore(); err != nil {
			s.deps.Log.Warn("reload egress after backup restore failed", "err", err)
			reloadErrors = append(reloadErrors, "egress")
		}
		if err := s.reloadResolversFromStore(); err != nil {
			s.deps.Log.Warn("reload resolvers after backup restore failed", "err", err)
			reloadErrors = append(reloadErrors, "resolvers")
		}
		if _, err := s.reloadEPGSources(); err != nil {
			s.deps.Log.Warn("reload EPG sources after backup restore failed", "err", err)
			reloadErrors = append(reloadErrors, "epg_sources")
		}
		s.lastAccessLogPrune.Store(0)
		if s.deps.Sessions != nil {
			for _, ch := range outcome.plan.Channels {
				if _, changed := outcome.changedResolvers[ch.Resolver]; changed && ch.Resolver != "" {
					s.deps.Sessions.RestartChannelMedia(ch.ID)
				}
			}
			if len(outcome.affectedChannels) > 0 {
				s.deps.Sessions.ReconcileChannels(outcome.affectedChannels)
			}
		}
	}

	resp := map[string]any{
		"ok":                   true,
		"applied":              req.Apply,
		"mode":                 mode,
		"summary":              outcome.summary,
		"preserved_secrets":    outcome.preservedSecrets,
		"missing_secrets":      outcome.missingSecrets,
		"tls_restart_required": outcome.tlsRestartRequired,
		"warnings":             nonNilStrings(outcome.warnings),
	}
	if len(reloadErrors) > 0 {
		resp["reload_errors"] = reloadErrors
	}
	writeJSON(w, http.StatusOK, resp)
}

func nonNilStrings(v []string) []string {
	if v == nil {
		return []string{}
	}
	return v
}

func (s *Server) planConfigurationRestore(bundle configurationBackupBundle, mode string) (restoreOutcome, error) {
	isReplace := mode == "replace"
	var plan store.ConfigurationBackupPlan
	var summary backupRestoreSummary
	preservedSecrets := 0
	missingSecrets := 0
	tlsRestartRequired := false

	curChannels, err := s.deps.Store.ListChannels(true)
	if err != nil {
		return restoreOutcome{}, apperr.Internal(err)
	}
	curResolvers, err := s.deps.Store.ListResolverProfiles()
	if err != nil {
		return restoreOutcome{}, apperr.Internal(err)
	}
	curEPGRows, err := s.deps.Store.ListEPGSources()
	if err != nil {
		return restoreOutcome{}, apperr.Internal(err)
	}
	curEgress, _, err := s.currentEgressDraft()
	if err != nil {
		return restoreOutcome{}, apperr.Internal(err)
	}
	curRT, err := s.deps.Store.GetRuntimeSettingsSnapshot()
	if err != nil {
		return restoreOutcome{}, apperr.Internal(err)
	}
	curTLS, err := s.tlsEnabled()
	if err != nil {
		return restoreOutcome{}, apperr.Internal(err)
	}
	curPublicBase := s.deps.Catalog.PublicBase()
	curRetention := firstNonEmpty(curRT.Values["access_log_retention_days"], "30")
	curDefKeyRes := s.currentDefaultKeyResolver()

	targetDefKeyRes := curDefKeyRes
	if isReplace {
		targetDefKeyRes = ""
		plan.HasDefaultKeyResolver = true
	}
	if bundle.Settings != nil {
		if bundle.Settings.PublicBaseURL != nil {
			base := strings.TrimRight(strings.TrimSpace(*bundle.Settings.PublicBaseURL), "/")
			if base != "" {
				parsed, pErr := url.Parse(base)
				if pErr != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
					return restoreOutcome{}, apperr.New(apperr.CodeInvalid, http.StatusBadRequest, "settings.public_base_url invalid")
				}
			}
			plan.PublicBaseURL = base
			plan.HasPublicBaseURL = true
			if base != curPublicBase {
				summary.SettingsChanged++
			}
		}
		if bundle.Settings.AccessLogRetentionDays != nil {
			rawDays := strings.TrimSpace(*bundle.Settings.AccessLogRetentionDays)
			days, dErr := strconv.Atoi(rawDays)
			if dErr != nil || days < 1 || days > 3650 {
				return restoreOutcome{}, apperr.New(apperr.CodeInvalid, http.StatusBadRequest, "settings.access_log_retention_days invalid")
			}
			plan.AccessLogRetentionDays = strconv.Itoa(days)
			plan.HasRetentionDays = true
			if plan.AccessLogRetentionDays != curRetention {
				summary.SettingsChanged++
			}
		}
		if bundle.Settings.TLSEnabled != nil {
			wantTLS := *bundle.Settings.TLSEnabled
			if wantTLS && !curTLS {
				if tlsErr, _ := s.tlsStatus()["tls_certificate_error"].(string); strings.TrimSpace(tlsErr) != "" {
					return restoreOutcome{}, apperr.New(apperr.CodeInvalid, http.StatusBadRequest, "cannot enable HTTPS while TLS certificate is unavailable")
				}
			}
			plan.TLSEnabled = wantTLS
			plan.HasTLSEnabled = true
			if wantTLS != curTLS {
				tlsRestartRequired = true
				summary.SettingsChanged++
			}
		}
		if bundle.Settings.DefaultKeyResolver != nil {
			targetDefKeyRes = strings.TrimSpace(*bundle.Settings.DefaultKeyResolver)
			plan.DefaultKeyResolver = targetDefKeyRes
			plan.HasDefaultKeyResolver = true
		}
	}
	plan.DefaultKeyResolver = targetDefKeyRes
	if plan.HasDefaultKeyResolver && targetDefKeyRes != curDefKeyRes {
		summary.SettingsChanged++
	}

	curChannelByID := make(map[string]config.Channel, len(curChannels))
	for _, ch := range curChannels {
		curChannelByID[ch.ID] = ch
	}
	incomingChannelByID := make(map[string]config.Channel, len(bundle.Channels))
	incomingChannelOrder := make([]string, 0, len(bundle.Channels))
	for _, rawCh := range bundle.Channels {
		ch := rawCh
		ch.ID = strings.TrimSpace(ch.ID)
		if ch.ID == "" {
			return restoreOutcome{}, apperr.New(apperr.CodeInvalid, http.StatusBadRequest, "channel id required")
		}
		if _, dup := incomingChannelByID[ch.ID]; dup {
			return restoreOutcome{}, apperr.New(apperr.CodeInvalid, http.StatusBadRequest, fmt.Sprintf("duplicate channel id %q in backup", ch.ID))
		}
		prev, existed := curChannelByID[ch.ID]
		var pres, miss int
		ch.Headers, pres, miss = restoreSensitiveHeaders(ch.Headers, prev.Headers, existed && s.sameChannelTarget(ch, prev))
		preservedSecrets += pres
		missingSecrets += miss
		ch = catalog.NormalizeChannel(ch)
		incomingChannelByID[ch.ID] = ch
		incomingChannelOrder = append(incomingChannelOrder, ch.ID)
		if existed {
			summary.Channels.Updated++
		} else {
			summary.Channels.Created++
		}
	}
	var resultingChannels []config.Channel
	if isReplace {
		resultingChannels = make([]config.Channel, 0, len(incomingChannelOrder))
		for _, id := range incomingChannelOrder {
			resultingChannels = append(resultingChannels, incomingChannelByID[id])
		}
		for _, cur := range curChannels {
			if _, keep := incomingChannelByID[cur.ID]; !keep {
				summary.Channels.Deleted++
			}
		}
	} else {
		resultingChannels = make([]config.Channel, 0, len(curChannels)+len(incomingChannelOrder))
		placed := make(map[string]struct{}, len(curChannels))
		for _, cur := range curChannels {
			if updated, ok := incomingChannelByID[cur.ID]; ok {
				resultingChannels = append(resultingChannels, updated)
			} else {
				resultingChannels = append(resultingChannels, cur)
			}
			placed[cur.ID] = struct{}{}
		}
		for _, id := range incomingChannelOrder {
			if _, ok := placed[id]; !ok {
				resultingChannels = append(resultingChannels, incomingChannelByID[id])
			}
		}
	}
	summary.Channels.Total = len(resultingChannels)
	resultingChannelSet := make(map[string]struct{}, len(resultingChannels))
	affectedChannels := make([]string, 0, len(curChannels)+len(resultingChannels))
	for _, ch := range resultingChannels {
		resultingChannelSet[ch.ID] = struct{}{}
		affectedChannels = append(affectedChannels, ch.ID)
	}
	for _, cur := range curChannels {
		if _, ok := resultingChannelSet[cur.ID]; !ok {
			affectedChannels = append(affectedChannels, cur.ID)
		}
	}

	curProxyByID := make(map[string]store.ProxyProfileRow, len(curEgress.Proxies))
	for _, p := range curEgress.Proxies {
		curProxyByID[p.ID] = p
	}
	curRuleByID := make(map[string]store.ProxyRuleRow, len(curEgress.Rules))
	for _, r := range curEgress.Rules {
		curRuleByID[r.ID] = r
	}

	targetDraft := egressDraft{
		Default:         curEgress.Default,
		PlaylistPolicy:  curEgress.PlaylistPolicy,
		DockerProxyHost: curEgress.DockerProxyHost,
	}
	if isReplace {
		targetDraft.Default = firstNonEmpty(s.deps.Cfg.Egress.Default, proxyegress.Direct)
		targetDraft.PlaylistPolicy = firstNonEmpty(s.deps.Cfg.Egress.PlaylistPolicy, string(proxyegress.PolicyRewrite))
		targetDraft.DockerProxyHost = firstNonEmpty(s.deps.Cfg.Egress.DockerProxyHost, "host.docker.internal")
	}

	incomingProxyByID := make(map[string]store.ProxyProfileRow)
	incomingProxyOrder := make([]string, 0)
	incomingRuleByID := make(map[string]store.ProxyRuleRow)
	incomingRuleOrder := make([]string, 0)

	if bundle.Egress != nil {
		if strings.TrimSpace(bundle.Egress.Default) != "" {
			targetDraft.Default = strings.TrimSpace(bundle.Egress.Default)
		}
		if strings.TrimSpace(bundle.Egress.PlaylistPolicy) != "" {
			targetDraft.PlaylistPolicy = strings.TrimSpace(bundle.Egress.PlaylistPolicy)
		}
		if strings.TrimSpace(bundle.Egress.DockerProxyHost) != "" {
			targetDraft.DockerProxyHost = strings.TrimSpace(bundle.Egress.DockerProxyHost)
		}
		for _, rawP := range bundle.Egress.Proxies {
			id := strings.TrimSpace(rawP.ID)
			if id == "" {
				return restoreOutcome{}, apperr.New(apperr.CodeInvalid, http.StatusBadRequest, "proxy id required")
			}
			if _, dup := incomingProxyByID[id]; dup {
				return restoreOutcome{}, apperr.New(apperr.CodeInvalid, http.StatusBadRequest, fmt.Sprintf("duplicate proxy id %q in backup", id))
			}
			prev, existed := curProxyByID[id]
			var prevPtr *store.ProxyProfileRow
			if existed {
				prevPtr = &prev
			}
			finalURL, pres, miss := preserveProxyURLCredentials(rawP.URL, rawP.CredentialConfigured, prevPtr)
			preservedSecrets += pres
			missingSecrets += miss
			row := store.ProxyProfileRow{
				ID:       id,
				Name:     strings.TrimSpace(rawP.Name),
				URL:      finalURL,
				Disabled: rawP.Disabled,
			}
			if err := validateProxyProfile(row); err != nil {
				return restoreOutcome{}, apperr.New(apperr.CodeInvalid, http.StatusBadRequest, fmt.Sprintf("proxy %q: %v", id, err))
			}
			incomingProxyByID[id] = row
			incomingProxyOrder = append(incomingProxyOrder, id)
			if existed {
				summary.Proxies.Updated++
			} else {
				summary.Proxies.Created++
			}
		}
		for _, rawR := range bundle.Egress.Rules {
			id := strings.TrimSpace(rawR.ID)
			if id == "" {
				return restoreOutcome{}, apperr.New(apperr.CodeInvalid, http.StatusBadRequest, "egress rule id required")
			}
			if _, dup := incomingRuleByID[id]; dup {
				return restoreOutcome{}, apperr.New(apperr.CodeInvalid, http.StatusBadRequest, fmt.Sprintf("duplicate egress rule id %q in backup", id))
			}
			if chID, isManaged := strings.CutPrefix(id, "kiln-channel:"); isManaged {
				if _, exists := resultingChannelSet[chID]; !exists {
					continue
				}
			}
			row := store.ProxyRuleRow{
				ID:       id,
				Priority: rawR.Priority,
				Kind:     strings.TrimSpace(rawR.Kind),
				Pattern:  strings.TrimSpace(rawR.Pattern),
				ProxyID:  strings.TrimSpace(rawR.Proxy),
				Disabled: rawR.Disabled,
			}
			incomingRuleByID[id] = row
			incomingRuleOrder = append(incomingRuleOrder, id)
			if _, existed := curRuleByID[id]; existed {
				summary.Rules.Updated++
			} else {
				summary.Rules.Created++
			}
		}
	}

	if isReplace {
		for _, id := range incomingProxyOrder {
			targetDraft.Proxies = append(targetDraft.Proxies, incomingProxyByID[id])
		}
		for _, cur := range curEgress.Proxies {
			if _, keep := incomingProxyByID[cur.ID]; !keep {
				summary.Proxies.Deleted++
			}
		}
		for _, id := range incomingRuleOrder {
			targetDraft.Rules = append(targetDraft.Rules, incomingRuleByID[id])
		}
		for _, cur := range curEgress.Rules {
			if _, keep := incomingRuleByID[cur.ID]; !keep {
				summary.Rules.Deleted++
			}
		}
	} else {
		placedP := make(map[string]struct{}, len(curEgress.Proxies))
		for _, cur := range curEgress.Proxies {
			if updated, ok := incomingProxyByID[cur.ID]; ok {
				targetDraft.Proxies = append(targetDraft.Proxies, updated)
			} else {
				targetDraft.Proxies = append(targetDraft.Proxies, cur)
			}
			placedP[cur.ID] = struct{}{}
		}
		for _, id := range incomingProxyOrder {
			if _, ok := placedP[id]; !ok {
				targetDraft.Proxies = append(targetDraft.Proxies, incomingProxyByID[id])
			}
		}
		placedR := make(map[string]struct{}, len(curEgress.Rules))
		for _, cur := range curEgress.Rules {
			if chID, isManaged := strings.CutPrefix(cur.ID, "kiln-channel:"); isManaged {
				if _, exists := resultingChannelSet[chID]; !exists {
					continue
				}
			}
			if updated, ok := incomingRuleByID[cur.ID]; ok {
				targetDraft.Rules = append(targetDraft.Rules, updated)
			} else {
				targetDraft.Rules = append(targetDraft.Rules, cur)
			}
			placedR[cur.ID] = struct{}{}
		}
		for _, id := range incomingRuleOrder {
			if _, ok := placedR[id]; !ok {
				targetDraft.Rules = append(targetDraft.Rules, incomingRuleByID[id])
			}
		}
	}

	normalizedEgress, _, err := normalizeEgressDraft(targetDraft, curEgress.Proxies)
	if err != nil {
		return restoreOutcome{}, apperr.New(apperr.CodeInvalid, http.StatusBadRequest, fmt.Sprintf("egress: %v", err))
	}
	if normalizedEgress.Default != curEgress.Default ||
		normalizedEgress.PlaylistPolicy != curEgress.PlaylistPolicy ||
		normalizedEgress.DockerProxyHost != curEgress.DockerProxyHost {
		summary.SettingsChanged++
	}
	plan.ReplaceEgressSettings = isReplace || bundle.Egress != nil
	plan.EgressDefault = normalizedEgress.Default
	plan.PlaylistPolicy = normalizedEgress.PlaylistPolicy
	plan.DockerProxyHost = normalizedEgress.DockerProxyHost
	plan.Proxies = normalizedEgress.Proxies
	plan.Rules = normalizedEgress.Rules
	summary.Proxies.Total = len(plan.Proxies)
	summary.Rules.Total = len(plan.Rules)

	curResolverByID := make(map[string]config.ResolverProfile, len(curResolvers))
	for _, r := range curResolvers {
		curResolverByID[r.ID] = r
	}
	incomingResolverByID := make(map[string]config.ResolverProfile, len(bundle.Resolvers))
	incomingResolverOrder := make([]string, 0, len(bundle.Resolvers))
	for _, rawR := range bundle.Resolvers {
		r := rawR
		r.ID = strings.TrimSpace(r.ID)
		if r.ID == "" {
			return restoreOutcome{}, apperr.New(apperr.CodeInvalid, http.StatusBadRequest, "resolver id required")
		}
		if _, dup := incomingResolverByID[r.ID]; dup {
			return restoreOutcome{}, apperr.New(apperr.CodeInvalid, http.StatusBadRequest, fmt.Sprintf("duplicate resolver id %q in backup", r.ID))
		}
		prev, existed := curResolverByID[r.ID]
		var pres, miss int
		r.Headers, pres, miss = restoreSensitiveHeaders(r.Headers, prev.Headers, existed && sameResolverEndpoints(r, prev))
		preservedSecrets += pres
		missingSecrets += miss
		r = config.NormalizeResolverProfile(r)
		if err := config.ValidateResolverProfile(r); err != nil {
			return restoreOutcome{}, apperr.New(apperr.CodeInvalid, http.StatusBadRequest, fmt.Sprintf("resolver %q: %v", r.ID, err))
		}
		incomingResolverByID[r.ID] = r
		incomingResolverOrder = append(incomingResolverOrder, r.ID)
		if existed {
			summary.Resolvers.Updated++
		} else {
			summary.Resolvers.Created++
		}
	}
	if isReplace {
		for _, id := range incomingResolverOrder {
			plan.Resolvers = append(plan.Resolvers, incomingResolverByID[id])
		}
		for _, cur := range curResolvers {
			if _, keep := incomingResolverByID[cur.ID]; !keep {
				summary.Resolvers.Deleted++
			}
		}
	} else {
		placed := make(map[string]struct{}, len(curResolvers))
		for _, cur := range curResolvers {
			if updated, ok := incomingResolverByID[cur.ID]; ok {
				plan.Resolvers = append(plan.Resolvers, updated)
			} else {
				plan.Resolvers = append(plan.Resolvers, cur)
			}
			placed[cur.ID] = struct{}{}
		}
		for _, id := range incomingResolverOrder {
			if _, ok := placed[id]; !ok {
				plan.Resolvers = append(plan.Resolvers, incomingResolverByID[id])
			}
		}
	}
	summary.Resolvers.Total = len(plan.Resolvers)

	resultingResolverByID := make(map[string]config.ResolverProfile, len(plan.Resolvers))
	for _, r := range plan.Resolvers {
		resultingResolverByID[r.ID] = r
	}
	changedResolvers := make(map[string]struct{})
	for id, cur := range curResolverByID {
		next, ok := resultingResolverByID[id]
		if !ok || resolverSourceChanged(cur, next) {
			changedResolvers[id] = struct{}{}
		}
	}

	curEPGByID := make(map[string]store.EPGSourceRow, len(curEPGRows))
	for _, row := range curEPGRows {
		curEPGByID[row.ID] = row
	}
	epgSoftDeletes := 0
	incomingEPGByID := make(map[string]store.EPGSourceRow, len(bundle.EPGSources))
	incomingEPGOrder := make([]string, 0, len(bundle.EPGSources))
	for _, rawSrc := range bundle.EPGSources {
		id := strings.TrimSpace(rawSrc.ID)
		if id == "" {
			return restoreOutcome{}, apperr.New(apperr.CodeInvalid, http.StatusBadRequest, "EPG source id required")
		}
		if _, dup := incomingEPGByID[id]; dup {
			return restoreOutcome{}, apperr.New(apperr.CodeInvalid, http.StatusBadRequest, fmt.Sprintf("duplicate EPG source id %q in backup", id))
		}
		proxy := strings.TrimSpace(rawSrc.Proxy)
		if proxy == "" {
			proxy = "direct"
		}
		row := store.EPGSourceRow{
			ID:       id,
			Name:     strings.TrimSpace(rawSrc.Name),
			URL:      strings.TrimSpace(rawSrc.URL),
			Timezone: strings.TrimSpace(rawSrc.Timezone),
			Proxy:    proxy,
			Enabled:  rawSrc.Enabled && !rawSrc.Deleted,
			Deleted:  rawSrc.Deleted,
		}
		if !row.Deleted {
			effectiveURL := row.URL
			effectiveTZ := row.Timezone
			if preset, ok := epg.Preset(row.ID); ok {
				if effectiveURL == "" {
					effectiveURL = preset.URL
				}
				if effectiveTZ == "" {
					effectiveTZ = preset.Timezone
				}
			}
			parsed, uErr := url.ParseRequestURI(effectiveURL)
			if uErr != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
				return restoreOutcome{}, apperr.New(apperr.CodeInvalid, http.StatusBadRequest, fmt.Sprintf("EPG source %q: URL invalid", row.ID))
			}
			if effectiveTZ != "" {
				if _, tzErr := time.LoadLocation(effectiveTZ); tzErr != nil {
					return restoreOutcome{}, apperr.New(apperr.CodeInvalid, http.StatusBadRequest, fmt.Sprintf("EPG source %q: timezone invalid", row.ID))
				}
			}
		}
		incomingEPGByID[id] = row
		incomingEPGOrder = append(incomingEPGOrder, id)
		if prevSrc, existed := curEPGByID[id]; row.Deleted && existed && !prevSrc.Deleted {
			epgSoftDeletes++
		}
		if _, existed := curEPGByID[id]; existed {
			summary.EPGSources.Updated++
		} else {
			summary.EPGSources.Created++
		}
	}
	if isReplace {
		for _, id := range incomingEPGOrder {
			plan.EPGSources = append(plan.EPGSources, incomingEPGByID[id])
		}
		for _, cur := range curEPGRows {
			if _, keep := incomingEPGByID[cur.ID]; !keep {
				summary.EPGSources.Deleted++
			}
		}
	} else {
		placed := make(map[string]struct{}, len(curEPGRows))
		for _, cur := range curEPGRows {
			if updated, ok := incomingEPGByID[cur.ID]; ok {
				plan.EPGSources = append(plan.EPGSources, updated)
			} else {
				plan.EPGSources = append(plan.EPGSources, cur)
			}
			placed[cur.ID] = struct{}{}
		}
		for _, id := range incomingEPGOrder {
			if _, ok := placed[id]; !ok {
				plan.EPGSources = append(plan.EPGSources, incomingEPGByID[id])
			}
		}
	}
	summary.EPGSources.Total = len(plan.EPGSources)

	for _, ch := range resultingChannels {
		if err := store.ValidateChannel(ch, s.deps.Cfg.Upstreams, true); err != nil {
			return restoreOutcome{}, apperr.New(apperr.CodeInvalid, http.StatusBadRequest, fmt.Sprintf("channel %q: %v", ch.ID, err))
		}
		if err := config.ValidateEngineSelection(s.deps.Cfg.EngineFor(ch), ch.Selection); err != nil {
			return restoreOutcome{}, apperr.New(apperr.CodeInvalid, http.StatusBadRequest, fmt.Sprintf("channel %q: %v", ch.ID, err))
		}
	}
	resultingProxyByID := make(map[string]store.ProxyProfileRow, len(plan.Proxies))
	for _, p := range plan.Proxies {
		resultingProxyByID[p.ID] = p
	}
	currentProxyByID := make(map[string]store.ProxyProfileRow, len(curEgress.Proxies))
	for _, p := range curEgress.Proxies {
		currentProxyByID[p.ID] = p
	}
	baseline := s.graphViolations(configGraph{
		channels:           curChannels,
		resolvers:          curResolverByID,
		proxies:            currentProxyByID,
		epgSources:         curEPGRows,
		defaultKeyResolver: curDefKeyRes,
	})
	resulting := s.graphViolations(configGraph{
		channels:           resultingChannels,
		resolvers:          resultingResolverByID,
		proxies:            resultingProxyByID,
		epgSources:         plan.EPGSources,
		defaultKeyResolver: targetDefKeyRes,
	})
	if introduced := introducedViolations(resulting, baseline); len(introduced) > 0 {
		return restoreOutcome{}, apperr.New(apperr.CodeInvalid, http.StatusBadRequest, graphError(introduced).Error())
	}
	plan.Channels = resultingChannels

	return restoreOutcome{
		plan:               plan,
		summary:            summary,
		affectedChannels:   affectedChannels,
		changedResolvers:   changedResolvers,
		preservedSecrets:   preservedSecrets,
		missingSecrets:     missingSecrets,
		tlsRestartRequired: tlsRestartRequired,
		epgSoftDeletes:     epgSoftDeletes,
		warnings:           introducedViolations(resulting, introducedViolations(resulting, baseline)),
	}, nil
}
