package instances

import (
	"encoding/json"
	"fmt"
	"slices"

	"github.com/poznik/alterme/core/internal/gate"
	"github.com/poznik/alterme/core/internal/manifest"
	"github.com/poznik/alterme/core/internal/store"
)

// AIRegistry describes installed callers and connector instances, even offline.
type AIRegistry struct {
	Operations         map[string][]string `json:"operations"` // operation -> module IDs
	Providers          map[string]string   `json:"providers"`  // instance -> module ID
	Spheres            []gate.Sphere       `json:"spheres,omitempty"`
	SpheresUnavailable bool                `json:"spheres_unavailable,omitempty"`
}

func aiRegistry(rows []store.Instance) (*AIRegistry, error) {
	reg := &AIRegistry{Operations: map[string][]string{}, Providers: map[string]string{}}
	for _, row := range rows {
		if row.Phase != store.PhaseReady {
			continue
		}
		// Read the accepted manifest snapshot, independent of catalog refreshes.
		var m struct {
			Uses     manifest.Uses     `json:"uses"`
			Provides manifest.Provides `json:"provides"`
		}
		if err := json.Unmarshal(row.Manifest, &m); err != nil {
			return nil, fmt.Errorf("манифест %s: %w", row.Name, err)
		}
		for _, a := range m.Uses.AI {
			if !a.SyncLLM() && !a.JobLLM() {
				continue
			}
			if !slices.Contains(reg.Operations[a.Op], row.Module) {
				reg.Operations[a.Op] = append(reg.Operations[a.Op], row.Module)
			}
		}
		for _, rpc := range m.Provides.RPC {
			if rpc.Interface == "llm-provider.v1" && slices.Contains(rpc.Methods, "complete") {
				reg.Providers[row.Name] = row.Module
			}
		}
	}
	return reg, nil
}

// validateModuleConfig handles cross-field constraints after schema validation.
func validateModuleConfig(m *manifest.Manifest, raw map[string]any) (map[string]any, error) {
	cfg, err := ValidateConfig(m.Config, raw)
	if err != nil || m.ID != "ai-router" {
		return cfg, err
	}
	var policy struct {
		Providers []struct{ Instance string }
		Routes    []struct {
			Op    string
			Chain []struct{ Provider string }
		}
	}
	b, err := json.Marshal(cfg)
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(b, &policy); err != nil {
		return nil, err
	}
	invalid := func(path, message string) error {
		return &ConfigError{Fields: []manifest.FieldError{{Path: path, Message: message}}}
	}
	providers := map[string]bool{}
	for i, p := range policy.Providers {
		if providers[p.Instance] {
			return nil, invalid(fmt.Sprintf("/providers/%d/instance", i), "провайдер уже настроен")
		}
		providers[p.Instance] = true
	}
	operations := map[string]bool{}
	for i, r := range policy.Routes {
		if operations[r.Op] {
			return nil, invalid(fmt.Sprintf("/routes/%d/op", i), "маршрут операции уже задан")
		}
		operations[r.Op] = true
		for j, step := range r.Chain {
			if !providers[step.Provider] {
				return nil, invalid(fmt.Sprintf("/routes/%d/chain/%d/provider", i, j), "провайдер не настроен")
			}
		}
	}
	return cfg, nil
}
