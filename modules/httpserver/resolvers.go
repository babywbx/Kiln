//go:build !lite

package httpserver

import (
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/babywbx/kiln/modules/apperr"
	"github.com/babywbx/kiln/modules/config"
	"github.com/babywbx/kiln/modules/packager/mpd"
	"github.com/babywbx/kiln/modules/resolver"
	"github.com/babywbx/kiln/modules/store"
)

type publicResolverRow struct {
	ID        string            `json:"id"`
	Name      string            `json:"name,omitempty"`
	SourceURL string            `json:"source_url,omitempty"`
	KeyURL    string            `json:"key_url,omitempty"`
	Proxy     string            `json:"proxy"`
	Headers   map[string]string `json:"headers,omitempty"`
	TimeoutMS int               `json:"timeout_ms"`
	Disabled  bool              `json:"disabled"`
	Revision  int64             `json:"revision"`
	UpdatedAt int64             `json:"updated_at"`
}

func maskResolverHeaders(h map[string]string) map[string]string {
	if len(h) == 0 {
		return nil
	}
	out := make(map[string]string, len(h))
	for k, v := range h {
		if sensitiveHeader(k) {
			out[k] = ""
		} else {
			out[k] = v
		}
	}
	return out
}

func backfillSensitiveHeaders(dst, existing map[string]string) map[string]string {
	if len(existing) == 0 {
		return dst
	}
	for k, prevVal := range existing {
		if !sensitiveHeader(k) {
			continue
		}
		curVal, present := dst[k]
		if present && strings.TrimSpace(curVal) == "" {
			dst[k] = prevVal
		}
	}
	return dst
}

func toPublicResolverRow(row store.ResolverProfileRow) publicResolverRow {
	p := config.NormalizeResolverProfile(row.Profile)
	return publicResolverRow{
		ID:        p.ID,
		Name:      p.Name,
		SourceURL: p.SourceURL,
		KeyURL:    p.KeyURL,
		Proxy:     p.Proxy,
		Headers:   maskResolverHeaders(p.Headers),
		TimeoutMS: p.TimeoutMS,
		Disabled:  p.Disabled,
		Revision:  row.Revision,
		UpdatedAt: row.UpdatedAt,
	}
}

func (s *Server) currentDefaultKeyResolver() string {
	if s.deps.Store != nil {
		if val, ok, err := s.deps.Store.GetSetting("default_key_resolver"); err == nil && ok {
			return strings.TrimSpace(val)
		}
	}
	return strings.TrimSpace(s.deps.Cfg.Packager.KeyResolver)
}

func (s *Server) reloadResolversFromStore() error {
	if s.deps.Sessions == nil {
		return nil
	}
	if s.deps.Store == nil {
		s.deps.Sessions.ReloadResolvers(s.deps.Cfg.Resolvers, s.deps.Cfg.Packager.KeyResolver, s.deps.Cfg.Egress.TrustProxyDNS)
		return nil
	}
	profiles, err := s.deps.Store.ListResolverProfiles()
	if err != nil {
		return err
	}
	s.deps.Sessions.ReloadResolvers(profiles, s.currentDefaultKeyResolver(), s.deps.Cfg.Egress.TrustProxyDNS)
	return nil
}

func (s *Server) validateResolverProxy(proxyID string, resolverDisabled bool) error {
	proxyID = strings.TrimSpace(proxyID)
	if proxyID == "" || proxyID == "direct" || proxyID == "auto" {
		return nil
	}
	if s.deps.Store != nil {
		profiles, err := s.deps.Store.ListProxyProfiles()
		if err != nil {
			return err
		}
		for _, p := range profiles {
			if p.ID == proxyID {
				if !resolverDisabled && p.Disabled {
					return errors.New("resolver proxy profile is disabled")
				}
				return nil
			}
		}
		return errors.New("resolver references unknown proxy profile")
	}
	for _, p := range s.deps.Cfg.Proxies {
		if p.ID == proxyID {
			if !resolverDisabled && p.Disabled {
				return errors.New("resolver proxy profile is disabled")
			}
			return nil
		}
	}
	return errors.New("resolver references unknown proxy profile")
}

func (s *Server) handleAdminListResolvers(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdmin(w, r) {
		return
	}
	defaultKey := s.currentDefaultKeyResolver()
	if s.deps.Store != nil {
		rows, err := s.deps.Store.ListResolverProfileRows()
		if err != nil {
			writeAppErr(w, apperr.Internal(err))
			return
		}
		out := make([]publicResolverRow, len(rows))
		for i, row := range rows {
			out[i] = toPublicResolverRow(row)
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"resolvers":            out,
			"default_key_resolver": defaultKey,
			"source":               "sqlite",
		})
		return
	}
	out := make([]publicResolverRow, len(s.deps.Cfg.Resolvers))
	for i, p := range s.deps.Cfg.Resolvers {
		out[i] = toPublicResolverRow(store.ResolverProfileRow{Profile: p, Revision: 1})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"resolvers":            out,
		"default_key_resolver": defaultKey,
		"source":               "memory",
	})
}

func (s *Server) handleAdminCreateResolver(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdmin(w, r) {
		return
	}
	if s.deps.Store == nil {
		writeAppErr(w, apperr.New(apperr.CodeInternal, http.StatusInternalServerError, "store unavailable"))
		return
	}
	var profile config.ResolverProfile
	if err := json.NewDecoder(io.LimitReader(r.Body, s.deps.Cfg.Security.MaxBodyBytes)).Decode(&profile); err != nil {
		writeAppErr(w, apperr.New(apperr.CodeInvalid, http.StatusBadRequest, "invalid json"))
		return
	}
	profile = config.NormalizeResolverProfile(profile)
	if err := config.ValidateResolverProfile(profile); err != nil {
		writeAppErr(w, apperr.New(apperr.CodeInvalid, http.StatusBadRequest, err.Error()))
		return
	}
	if err := s.validateResolverProxy(profile.Proxy, profile.Disabled); err != nil {
		writeAppErr(w, apperr.New(apperr.CodeInvalid, http.StatusBadRequest, err.Error()))
		return
	}
	if _, exists, err := s.deps.Store.GetResolverProfileRow(profile.ID); err != nil {
		writeAppErr(w, apperr.Internal(err))
		return
	} else if exists {
		writeAppErr(w, apperr.New(apperr.CodeConflict, http.StatusConflict, "resolver id already exists"))
		return
	}
	saved, err := s.deps.Store.UpsertResolverProfile(profile, 0)
	if err != nil {
		writeAppErr(w, apperr.New(apperr.CodeInvalid, http.StatusBadRequest, err.Error()))
		return
	}
	if err := s.reloadResolversFromStore(); err != nil {
		writeAppErr(w, apperr.Internal(err))
		return
	}
	w.Header().Set("ETag", strconv.FormatInt(saved.Revision, 10))
	writeJSON(w, http.StatusCreated, map[string]any{"ok": true, "resolver": toPublicResolverRow(saved)})
}

func (s *Server) handleAdminUpdateResolver(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdmin(w, r) {
		return
	}
	if s.deps.Store == nil {
		writeAppErr(w, apperr.New(apperr.CodeInternal, http.StatusInternalServerError, "store unavailable"))
		return
	}
	id := strings.TrimSpace(r.PathValue("id"))
	expected := expectedRevision(r)
	if expected <= 0 {
		writeAppErr(w, apperr.New(apperr.CodeConflict, http.StatusPreconditionRequired, "If-Match revision required"))
		return
	}
	existing, found, err := s.deps.Store.GetResolverProfileRow(id)
	if err != nil {
		writeAppErr(w, apperr.Internal(err))
		return
	}
	if !found {
		writeAppErr(w, apperr.ErrNotFound)
		return
	}
	var profile config.ResolverProfile
	if err := json.NewDecoder(io.LimitReader(r.Body, s.deps.Cfg.Security.MaxBodyBytes)).Decode(&profile); err != nil {
		writeAppErr(w, apperr.New(apperr.CodeInvalid, http.StatusBadRequest, "invalid json"))
		return
	}
	profile.ID = id
	profile.Headers = backfillSensitiveHeaders(profile.Headers, existing.Profile.Headers)
	profile = config.NormalizeResolverProfile(profile)
	if err := config.ValidateResolverProfile(profile); err != nil {
		writeAppErr(w, apperr.New(apperr.CodeInvalid, http.StatusBadRequest, err.Error()))
		return
	}
	if err := s.validateResolverProxy(profile.Proxy, profile.Disabled); err != nil {
		writeAppErr(w, apperr.New(apperr.CodeInvalid, http.StatusBadRequest, err.Error()))
		return
	}
	if profile.Disabled && s.currentDefaultKeyResolver() == id {
		writeAppErr(w, apperr.New(apperr.CodeInvalid, http.StatusBadRequest, "cannot disable the active default key resolver"))
		return
	}
	saved, err := s.deps.Store.UpsertResolverProfile(profile, expected)
	if errors.Is(err, store.ErrRevisionConflict) {
		writeAppErr(w, apperr.New(apperr.CodeConflict, http.StatusConflict, "resolver was updated elsewhere"))
		return
	}
	if err != nil {
		writeAppErr(w, apperr.New(apperr.CodeInvalid, http.StatusBadRequest, err.Error()))
		return
	}
	if err := s.reloadResolversFromStore(); err != nil {
		writeAppErr(w, apperr.Internal(err))
		return
	}
	if s.deps.Sessions != nil && s.deps.Catalog != nil {
		if channels, cErr := s.deps.Catalog.List(false); cErr == nil {
			for _, ch := range channels {
				if ch.Resolver == id {
					s.deps.Sessions.ReloadChannel(ch.ID)
				}
			}
		}
	}
	w.Header().Set("ETag", strconv.FormatInt(saved.Revision, 10))
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "resolver": toPublicResolverRow(saved)})
}

func (s *Server) handleAdminDeleteResolver(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdmin(w, r) {
		return
	}
	if s.deps.Store == nil {
		writeAppErr(w, apperr.New(apperr.CodeInternal, http.StatusInternalServerError, "store unavailable"))
		return
	}
	id := strings.TrimSpace(r.PathValue("id"))
	expected := expectedRevision(r)
	if expected <= 0 {
		writeAppErr(w, apperr.New(apperr.CodeConflict, http.StatusPreconditionRequired, "If-Match revision required"))
		return
	}
	if s.currentDefaultKeyResolver() == id {
		writeAppErr(w, apperr.New(apperr.CodeConflict, http.StatusConflict, "resolver is configured as default_key_resolver"))
		return
	}
	err := s.deps.Store.DeleteResolverProfile(id, expected)
	if errors.Is(err, store.ErrRevisionConflict) {
		writeAppErr(w, apperr.New(apperr.CodeConflict, http.StatusConflict, "resolver was updated elsewhere or does not exist"))
		return
	}
	if err != nil {
		writeAppErr(w, apperr.New(apperr.CodeConflict, http.StatusConflict, err.Error()))
		return
	}
	if err := s.reloadResolversFromStore(); err != nil {
		writeAppErr(w, apperr.Internal(err))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleAdminSetDefaultKeyResolver(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdmin(w, r) {
		return
	}
	if s.deps.Store == nil {
		writeAppErr(w, apperr.New(apperr.CodeInternal, http.StatusInternalServerError, "store unavailable"))
		return
	}
	var req struct {
		ResolverID string `json:"resolver_id"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, s.deps.Cfg.Security.MaxBodyBytes)).Decode(&req); err != nil {
		writeAppErr(w, apperr.New(apperr.CodeInvalid, http.StatusBadRequest, "invalid json"))
		return
	}
	id := strings.TrimSpace(req.ResolverID)
	if id != "" {
		row, found, err := s.deps.Store.GetResolverProfileRow(id)
		if err != nil {
			writeAppErr(w, apperr.Internal(err))
			return
		}
		if !found {
			writeAppErr(w, apperr.New(apperr.CodeInvalid, http.StatusBadRequest, "unknown resolver"))
			return
		}
		if row.Profile.Disabled {
			writeAppErr(w, apperr.New(apperr.CodeInvalid, http.StatusBadRequest, "resolver is disabled"))
			return
		}
		if strings.TrimSpace(row.Profile.KeyURL) == "" {
			writeAppErr(w, apperr.New(apperr.CodeInvalid, http.StatusBadRequest, "resolver has no key_url"))
			return
		}
	}
	if err := s.deps.Store.SetSetting("default_key_resolver", id); err != nil {
		writeAppErr(w, apperr.Internal(err))
		return
	}
	if err := s.reloadResolversFromStore(); err != nil {
		writeAppErr(w, apperr.Internal(err))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "default_key_resolver": id})
}

func (s *Server) handleAdminTestResolver(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdmin(w, r) {
		return
	}
	var req struct {
		Profile   config.ResolverProfile `json:"profile"`
		SourceURL string                 `json:"test_source_url,omitempty"`
		KIDs      []string               `json:"test_kids,omitempty"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, s.deps.Cfg.Security.MaxBodyBytes)).Decode(&req); err != nil {
		writeAppErr(w, apperr.New(apperr.CodeInvalid, http.StatusBadRequest, "invalid json"))
		return
	}
	profile := req.Profile
	if profile.ID != "" && s.deps.Store != nil {
		if existing, found, err := s.deps.Store.GetResolverProfileRow(profile.ID); err == nil && found {
			if profile.Headers == nil {
				profile.Headers = maps.Clone(existing.Profile.Headers)
			} else {
				profile.Headers = backfillSensitiveHeaders(profile.Headers, existing.Profile.Headers)
			}
		}
	}
	if profile.ID == "" {
		profile.ID = "probe"
	}
	profile = config.NormalizeResolverProfile(profile)
	if err := config.ValidateResolverProfile(profile); err != nil {
		writeAppErr(w, apperr.New(apperr.CodeInvalid, http.StatusBadRequest, err.Error()))
		return
	}
	var resSvc *resolver.Service
	if s.deps.Sessions != nil {
		resSvc = s.deps.Sessions.Resolver()
	}
	if resSvc == nil {
		temp := resolver.New(resolver.Options{
			AllowedHosts:  s.deps.Cfg.ExplicitAllowedHostSet(),
			TrustProxyDNS: s.deps.Cfg.Egress.TrustProxyDNS,
			Router:        s.deps.Egress,
		})
		defer temp.Close()
		resSvc = temp
	}

	sampleSource := strings.TrimSpace(req.SourceURL)
	if sampleSource == "" {
		sampleSource = "https://example.com/live/probe.mpd"
	}
	dummyCh := config.Channel{ID: "probe-channel", Title: "Probe", Ingress: "dash", SourceURL: sampleSource}
	start := time.Now()
	var stageCtx json.RawMessage
	sourceTested := false
	resolvedHost := ""
	if profile.SourceURL != "" {
		sourceTested = true
		res, err := resSvc.ResolveSourceWithProfile(r.Context(), profile, resolver.SourceQuery{
			Channel:       dummyCh,
			BaseSourceURL: sampleSource,
			Reason:        resolver.ReasonProbe,
		})
		if err != nil {
			writeAppErr(w, err)
			return
		}
		stageCtx = res.Context
		resolvedHost = publicURL(res.SourceURL, false)
	}
	keyTested := false
	keysCount := 0
	if profile.KeyURL != "" && len(req.KIDs) > 0 {
		keyTested = true
		kRes, err := resSvc.ResolveKeysWithProfile(r.Context(), profile, resolver.KeyQuery{
			Channel:     dummyCh,
			SourceURL:   sampleSource,
			KIDs:        req.KIDs,
			Protections: []mpd.ProtectionInfo{},
			Context:     stageCtx,
		})
		if err != nil {
			writeAppErr(w, err)
			return
		}
		keysCount = len(kRes.Keys)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":            true,
		"dur_ms":        time.Since(start).Milliseconds(),
		"source_tested": sourceTested,
		"key_tested":    keyTested,
		"keys_resolved": keysCount,
		"resolved_url":  resolvedHost,
	})
}
