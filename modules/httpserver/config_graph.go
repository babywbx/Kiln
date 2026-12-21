//go:build !lite

package httpserver

import (
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"

	"github.com/babywbx/kiln/modules/apperr"
	"github.com/babywbx/kiln/modules/config"
	"github.com/babywbx/kiln/modules/store"
)

type configGraph struct {
	channels           []config.Channel
	resolvers          map[string]config.ResolverProfile
	proxies            map[string]store.ProxyProfileRow
	epgSources         []store.EPGSourceRow
	defaultKeyResolver string
}

func (s *Server) currentConfigGraph() (configGraph, error) {
	var g configGraph
	channels, err := s.deps.Store.ListChannels(true)
	if err != nil {
		return g, err
	}
	resolvers, err := s.deps.Store.ListResolverProfiles()
	if err != nil {
		return g, err
	}
	epgSources, err := s.deps.Store.ListEPGSources()
	if err != nil {
		return g, err
	}
	draft, _, err := s.currentEgressDraft()
	if err != nil {
		return g, err
	}
	g.channels = channels
	g.resolvers = make(map[string]config.ResolverProfile, len(resolvers))
	for _, r := range resolvers {
		g.resolvers[r.ID] = config.NormalizeResolverProfile(r)
	}
	g.proxies = make(map[string]store.ProxyProfileRow, len(draft.Proxies))
	for _, p := range draft.Proxies {
		g.proxies[p.ID] = p
	}
	g.epgSources = epgSources
	g.defaultKeyResolver = s.currentDefaultKeyResolver()
	return g, nil
}

func (s *Server) graphViolations(g configGraph) []string {
	var out []string
	proxyRef := func(owner, proxyID string, ownerDisabled bool) {
		proxyID = strings.TrimSpace(proxyID)
		if proxyID == "" || proxyID == "direct" || proxyID == "auto" {
			return
		}
		p, ok := g.proxies[proxyID]
		if !ok {
			out = append(out, fmt.Sprintf("%s references unknown proxy %q", owner, proxyID))
			return
		}
		if !ownerDisabled && p.Disabled {
			out = append(out, fmt.Sprintf("%s references disabled proxy %q", owner, proxyID))
		}
	}
	for _, id := range slices.Sorted(maps.Keys(g.resolvers)) {
		r := g.resolvers[id]
		proxyRef(fmt.Sprintf("resolver %q", id), r.Proxy, r.Disabled)
	}
	for _, src := range g.epgSources {
		if !src.Deleted {
			proxyRef(fmt.Sprintf("EPG source %q", src.ID), src.Proxy, !src.Enabled)
		}
	}
	defaultHasKeys := false
	if id := strings.TrimSpace(g.defaultKeyResolver); id != "" {
		def, ok := g.resolvers[id]
		switch {
		case !ok:
			out = append(out, fmt.Sprintf("default_key_resolver %q does not exist", id))
		case def.Disabled:
			out = append(out, fmt.Sprintf("default_key_resolver %q is disabled", id))
		case strings.TrimSpace(def.KeyURL) == "":
			out = append(out, fmt.Sprintf("default_key_resolver %q has no key_url", id))
		default:
			defaultHasKeys = true
		}
	}
	baseKeys := s.deps.Cfg.HasGlobalKeys() || s.deps.Cfg.Packager.AllowClearDASH
	for _, ch := range g.channels {
		hasKeys := baseKeys || defaultHasKeys
		if id := strings.TrimSpace(ch.Resolver); id != "" {
			res, ok := g.resolvers[id]
			if !ok {
				out = append(out, fmt.Sprintf("channel %q: unknown resolver %q", ch.ID, id))
				continue
			}
			if !ch.Disabled && res.Disabled {
				out = append(out, fmt.Sprintf("channel %q: resolver %q is disabled", ch.ID, id))
			}
			if !res.Disabled && strings.TrimSpace(res.KeyURL) != "" {
				hasKeys = true
			}
		}
		if strings.EqualFold(ch.Ingress, "dash") && !ch.Disabled && !hasKeys {
			out = append(out, fmt.Sprintf("channel %q: dash requires packager.keys_file, a key resolver, or packager.allow_clear_dash", ch.ID))
		}
	}
	return out
}

func introducedViolations(next, baseline []string) []string {
	known := make(map[string]struct{}, len(baseline))
	for _, v := range baseline {
		known[v] = struct{}{}
	}
	var out []string
	for _, v := range next {
		if _, ok := known[v]; !ok {
			out = append(out, v)
		}
	}
	return out
}

func (s *Server) checkGraphChange(mutate func(*configGraph)) error {
	current, err := s.currentConfigGraph()
	if err != nil {
		return err
	}
	baseline := s.graphViolations(current)
	next := current
	next.resolvers = maps.Clone(current.resolvers)
	next.proxies = maps.Clone(current.proxies)
	next.channels = slices.Clone(current.channels)
	next.epgSources = slices.Clone(current.epgSources)
	mutate(&next)
	if introduced := introducedViolations(s.graphViolations(next), baseline); len(introduced) > 0 {
		return graphError(introduced)
	}
	return nil
}

func (s *Server) writeGraphError(w http.ResponseWriter, mutate func(*configGraph)) bool {
	if s.deps.Store == nil {
		return true
	}
	err := s.checkGraphChange(mutate)
	if err == nil {
		return true
	}
	var gErr graphError
	if errors.As(err, &gErr) {
		writeAppErr(w, apperr.New(apperr.CodeInvalid, http.StatusBadRequest, gErr.Error()))
	} else {
		writeAppErr(w, apperr.Internal(err))
	}
	return false
}

type graphError []string

func (e graphError) Error() string {
	if len(e) > 3 {
		return strings.Join(e[:3], "; ") + fmt.Sprintf("; and %d more", len(e)-3)
	}
	return strings.Join(e, "; ")
}
