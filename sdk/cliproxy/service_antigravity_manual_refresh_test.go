package cliproxy

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v6/internal/modeldiscovery"
	sdkaccess "github.com/router-for-me/CLIProxyAPI/v6/sdk/access"
	"github.com/router-for-me/CLIProxyAPI/v6/sdk/api"
	coreauth "github.com/router-for-me/CLIProxyAPI/v6/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v6/sdk/config"
)

func TestAntigravityManualRefreshPreservesOAuthExclusions(t *testing.T) {
	const (
		shared       = "gemini-2.5-flash"
		providerOnly = "agv-hidden-provider"
		accountOnly  = "agv-hidden-account"
		aliasTarget  = "agv-alias-excluded-upstream"
		aliasBlocked = "agv-hidden-alias"
		kept         = "agv-kept"
		keptAlias    = "agv-kept-alias"
		fresh        = "agv-fresh"
		old          = "agv-stale-for-excluded-account"
	)
	var mode atomic.Int32
	var requests atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Method != http.MethodPost || r.URL.Path != "/v1internal:fetchAvailableModels" {
			t.Errorf("unexpected upstream request: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
			return
		}
		switch mode.Load() {
		case 1:
			http.Error(w, "fixture failure", http.StatusServiceUnavailable)
		case 2:
			fmt.Fprint(w, `{"models":{}}`)
		default:
			fmt.Fprintf(w, `{"models":{"%s":{},"%s":{},"%s":{},"%s":{},"%s":{},"%s":{}}}`, shared, providerOnly, accountOnly, aliasTarget, kept, fresh)
		}
	}))
	t.Cleanup(upstream.Close)

	ctx := t.Context()
	const publicKey = "fixture-public-api-key"
	cfg := &config.Config{
		SDKConfig:           config.SDKConfig{APIKeys: []string{publicKey}},
		AuthDir:             t.TempDir(),
		Routing:             config.RoutingConfig{IncludeDefaultGroup: true},
		OAuthExcludedModels: map[string][]string{"antigravity": {shared, "agv-HIDDEN-*"}},
		OAuthModelAlias: map[string][]config.OAuthModelAlias{"antigravity": {
			{Name: kept, Alias: keptAlias},
			{Name: aliasTarget, Alias: aliasBlocked},
			{Name: providerOnly, Alias: "agv-alias-of-blocked-model", Fork: true},
		}},
	}
	s := &Service{cfg: cfg, coreManager: coreauth.NewManager(nil, nil, nil), accessManager: sdkaccess.NewManager()}
	newAGV := func(id string) *coreauth.Auth {
		a := antigravityOAuthAuth(id)
		a.FileName = id + ".json"
		a.Attributes["base_url"] = upstream.URL
		a.Metadata = map[string]any{"access_token": "fixture-token", "expired": time.Now().Add(time.Hour).Format(time.RFC3339)}
		return a
	}
	providerAGV := newAGV("agv-manual-provider")
	accountAGV := newAGV("agv-manual-account")
	// File synthesis stores the complete provider + account set in this attribute.
	accountAGV.Attributes["excluded_models"] = shared + ", " + providerOnly + ", " + aliasBlocked + ", AGV-HIDDEN-ACCO*"
	allAGV := newAGV("agv-manual-all")
	allAGV.Attributes["excluded_models"] = "*"
	other := &coreauth.Auth{ID: "agv-manual-other", Provider: "gemini-cli", Status: coreauth.StatusActive}
	for _, a := range []*coreauth.Auth{providerAGV, accountAGV, allAGV, other} {
		if _, err := s.coreManager.Register(ctx, a); err != nil {
			t.Fatalf("register %s: %v", a.ID, err)
		}
		t.Cleanup(func() { GlobalModelRegistry().UnregisterClient(a.ID) })
		if a.Provider == "antigravity" {
			s.modelLists.store(a.ID, a.Provider, listedModels(a.Provider, shared, providerOnly, accountOnly, aliasTarget, kept), time.Now())
		}
		s.registerModelsForAuth(ctx, a)
	}
	s.startLiveModelLists(ctx)
	t.Cleanup(s.stopLiveModelLists)

	const password = "fixture-management"
	var engine *gin.Engine
	s.serverOptions = []api.ServerOption{
		api.WithEngineConfigurator(func(e *gin.Engine) { engine = e }),
		api.WithLocalManagementPassword(password),
		api.WithRequestLoggerFactory(nil),
	}
	srv := api.NewServer(cfg, s.coreManager, s.accessManager, filepath.Join(t.TempDir(), "config.yaml"), s.buildServerOptions()...)
	t.Cleanup(func() { _ = srv.Stop(t.Context()) })

	get := func(path string, dst any) {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.RemoteAddr = "127.0.0.1:1234"
		key := password
		if path == "/v1/models" {
			key = publicKey
		}
		req.Header.Set("Authorization", "Bearer "+key)
		resp := httptest.NewRecorder()
		engine.ServeHTTP(resp, req)
		if resp.Code != http.StatusOK {
			t.Fatalf("GET %s = %d: %s", path, resp.Code, resp.Body.String())
		}
		if err := json.Unmarshal(resp.Body.Bytes(), dst); err != nil {
			t.Fatalf("decode %s: %v", path, err)
		}
	}
	type entry struct {
		ID      string `json:"id"`
		Sources []struct {
			Provider string `json:"provider"`
		} `json:"sources"`
	}
	panel := func(a *coreauth.Auth, refresh bool, wantSource string, want ...string) {
		t.Helper()
		var result struct {
			Source string  `json:"source"`
			Models []entry `json:"models"`
		}
		path := "/v0/management/auth-files/models?name=" + a.FileName
		if refresh {
			path += "&refresh=1"
		}
		get(path, &result)
		if result.Source != wantSource {
			t.Fatalf("panel source for %s = %q, want %q", a.ID, result.Source, wantSource)
		}
		ids := make([]string, 0, len(result.Models))
		for _, m := range result.Models {
			ids = append(ids, m.ID)
		}
		slices.Sort(ids)
		if !slices.Equal(ids, want) || result.Models == nil {
			t.Fatalf("panel models for %s = %#v, want %v (an array)", a.ID, result.Models, want)
		}
		registered := modelIDs(GlobalModelRegistry().GetModelsForClient(a.ID))
		slices.Sort(registered)
		if !slices.Equal(registered, want) {
			t.Fatalf("registry for %s = %v, want %v", a.ID, registered, want)
		}
	}
	availability := func(wantFresh, wantOld bool) {
		t.Helper()
		for _, path := range []string{"/v1/models", "/v0/management/models/configured-availability"} {
			var result struct {
				Data []entry `json:"data"`
			}
			get(path, &result)
			seen := make(map[string]bool, len(result.Data))
			for _, m := range result.Data {
				seen[m.ID] = true
				if m.ID == shared && path != "/v1/models" {
					if len(m.Sources) != 1 || m.Sources[0].Provider != other.Provider {
						t.Fatalf("shared model sources = %+v, want only %s", m.Sources, other.Provider)
					}
				}
			}
			for _, id := range []string{kept, providerOnly, accountOnly, aliasTarget, aliasBlocked, "agv-alias-of-blocked-model"} {
				if seen[id] {
					t.Fatalf("GET %s exposes blocked or replaced model %s", path, id)
				}
			}
			if !seen[shared] || !seen[keptAlias] || seen[fresh] != wantFresh || seen[old] != wantOld {
				t.Fatalf("GET %s has unexpected shared, kept, fresh, or old model: %v", path, seen)
			}
		}
		reg := GlobalModelRegistry()
		if !reg.ClientSupportsModel(other.ID, shared) || hasModelID(reg.GetAvailableModelsByProvider("antigravity"), shared) {
			t.Fatal("the shared model must stay registered only on Gemini CLI")
		}
	}

	panel(providerAGV, false, "registry", keptAlias)
	panel(accountAGV, false, "registry", keptAlias)
	availability(false, false)
	panel(providerAGV, true, "upstream", fresh, keptAlias)
	panel(accountAGV, true, "upstream", fresh, keptAlias)
	if requests.Load() != 2 {
		t.Fatalf("got %d upstream requests, want both forced refreshes", requests.Load())
	}
	availability(true, false)

	// Simulate a stale runtime registration left behind before the fix. The
	// successful (nonempty) listing with '*' must unregister it, not fall back.
	GlobalModelRegistry().RegisterClient(allAGV.ID, allAGV.Provider, listedModels(allAGV.Provider, old))
	availability(true, true)
	panel(allAGV, true, "upstream")
	availability(true, false)

	mode.Store(1)
	panel(providerAGV, true, "registry", fresh, keptAlias)
	panel(allAGV, true, "registry")
	availability(true, false)
	mode.Store(2)
	panel(accountAGV, true, "registry", fresh, keptAlias)
	availability(true, false)
	if requests.Load() != 6 {
		t.Fatalf("got %d upstream requests, want all refreshes attempted", requests.Load())
	}
}

func TestAntigravityManualRefreshUsesTenantPolicy(t *testing.T) {
	const upstreamID = "agv-tenant-model"
	const tenant = "tenant-antigravity-test"
	ctx := t.Context()
	cfg := &config.Config{OAuthExcludedModels: map[string][]string{"antigravity": {"*"}}}
	t.Cleanup(modeldiscovery.SetTenantConfigForTest(func(base *config.Config, tenantID string) config.Config {
		if tenantID != tenant {
			t.Errorf("resolved config for unexpected tenant %s", tenantID)
		}
		c := *base
		c.OAuthExcludedModels = map[string][]string{"antigravity": {"agv-tenant-excluded"}}
		c.OAuthModelAlias = map[string][]config.OAuthModelAlias{"antigravity": {{Name: upstreamID, Alias: "agv-tenant-visible"}}}
		return c
	}))
	s := &Service{cfg: cfg, coreManager: coreauth.NewManager(nil, nil, nil)}
	a := antigravityOAuthAuth("agv-manual-tenant")
	a.TenantID = tenant
	if _, err := s.coreManager.Register(ctx, a); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { GlobalModelRegistry().UnregisterClient(a.ID) })
	s.liveModels.fetch = func(_ context.Context, _ *coreauth.Auth, _ *config.Config, provider string) ([]*ModelInfo, error) {
		return listedModels(provider, upstreamID, "agv-tenant-excluded"), nil
	}
	s.startLiveModelLists(ctx)
	t.Cleanup(s.stopLiveModelLists)
	wrongTenant := a.Clone()
	wrongTenant.TenantID = "another-tenant"
	if s.refreshAntigravityCredentialModels(wrongTenant) {
		t.Fatal("refresh accepted a credential from a different tenant")
	}
	if !s.refreshAntigravityCredentialModels(a) {
		t.Fatal("tenant credential refresh failed")
	}
	if got := modelIDs(GlobalModelRegistry().GetModelsForClient(a.ID)); !slices.Equal(got, []string{"agv-tenant-visible"}) {
		t.Fatalf("registered tenant models = %v, want only the tenant alias", got)
	}
}
