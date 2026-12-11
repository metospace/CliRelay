package cliproxy

import (
	"strings"

	coreauth "github.com/router-for-me/CLIProxyAPI/v6/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v6/sdk/config"
	log "github.com/sirupsen/logrus"
)

func (s *Service) backfillAntigravityModels(cfg *config.Config, source *coreauth.Auth, primaryModels []*ModelInfo) {
	if s == nil || s.coreManager == nil || len(primaryModels) == 0 {
		return
	}

	sourceID := source.ID
	tenantID := coreauth.NormalizedTenantID(source.TenantID)

	reg := GlobalModelRegistry()
	if reg == nil {
		return
	}
	for _, candidate := range s.coreManager.List() {
		if candidate == nil || candidate.Disabled || candidate.Status == coreauth.StatusDisabled ||
			coreauth.NormalizedTenantID(candidate.TenantID) != tenantID {
			continue
		}
		candidateID := strings.TrimSpace(candidate.ID)
		if candidateID == "" || candidateID == sourceID {
			continue
		}
		if !strings.EqualFold(strings.TrimSpace(candidate.Provider), "antigravity") {
			continue
		}
		if len(reg.GetModelsForClient(candidateID)) > 0 {
			continue
		}

		authKind := modelRegistrationAuthKind(candidate)
		excluded := modelRegistrationExclusions(cfg, candidate, "antigravity", authKind)
		models := applyAntigravityOAuthAliases(cfg, authKind, applyExcludedModels(primaryModels, excluded), excluded)
		if len(models) == 0 {
			continue
		}

		reg.RegisterClient(candidateID, "antigravity", applyModelPrefixes(models, candidate.Prefix, cfg != nil && cfg.ForceModelPrefix))
		log.Debugf("antigravity models backfilled for auth %s using primary model list", candidateID)
	}
}

func applyAntigravityOAuthAliases(cfg *config.Config, authKind string, models []*ModelInfo, excluded []string) []*ModelInfo {
	// The upstream IDs have already been filtered. An exclusion can also name
	// an alias, so filter mapped IDs before publishing them.
	return applyExcludedModels(applyOAuthModelAlias(cfg, "antigravity", authKind, models), excluded)
}
