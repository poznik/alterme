package instances

import (
	"errors"
	"reflect"
	"testing"

	"github.com/poznik/alterme/core/internal/manifest"
	"github.com/poznik/alterme/core/internal/store"
)

func TestAIRegistry(t *testing.T) {
	caller := []byte(`{"uses":{"ai":[{"op":"assistant.chat","kind":"llm"},{"op":"audio","kind":"stt"},{"op":"later","kind":"llm","mode":"async"}],"rpc":[{"interface":"llm-provider.v1","methods":["complete"]}]}}`)
	provider := []byte(`{"provides":{"rpc":[{"interface":"llm-provider.v1","methods":["complete"]}]}}`)
	reg, err := aiRegistry([]store.Instance{
		{Name: "alice", Module: "chat", Manifest: caller, Phase: store.PhaseReady},
		{Name: "bob", Module: "chat", Manifest: caller, Phase: store.PhaseReady},
		{Name: "other", Module: "other", Manifest: caller, Phase: store.PhaseReady},
		{Name: "model-a", Module: "fake", Manifest: provider, Phase: store.PhaseReady},
		{Name: "model-b", Module: "fake", Manifest: provider, Phase: store.PhaseReady},
		{Name: "pending", Module: "fake", Manifest: provider},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(reg.Operations, map[string][]string{"assistant.chat": {"chat", "other"}}) ||
		!reflect.DeepEqual(reg.Providers, map[string]string{"model-a": "fake", "model-b": "fake"}) {
		t.Fatalf("unexpected registry: %+v", reg)
	}
}

func TestRouterConfig(t *testing.T) {
	m := &manifest.Manifest{ID: "ai-router", Config: map[string]any{"type": "object"}}
	p := map[string]any{"instance": "model-a", "daily_requests": 100, "spheres": []string{}}
	r := map[string]any{"op": "assistant.chat", "chain": []any{map[string]any{"provider": "model-a", "model": "example-model"}}, "timeout_ms": 30000, "max_tokens": 1024}
	for _, tc := range []struct {
		providers, routes []any
		path              string
	}{
		{[]any{}, []any{}, ""},
		{[]any{p}, []any{r}, ""},
		{[]any{p, p}, []any{r}, "/providers/1/instance"},
		{[]any{p}, []any{r, r}, "/routes/1/op"},
		{[]any{}, []any{r}, "/routes/0/chain/0/provider"},
	} {
		_, err := validateModuleConfig(m, map[string]any{"providers": tc.providers, "routes": tc.routes})
		var ce *ConfigError
		if tc.path == "" {
			if err != nil {
				t.Fatal(err)
			}
		} else if !errors.As(err, &ce) || ce.Fields[0].Path != tc.path {
			t.Fatalf("want field error %s, got %v", tc.path, err)
		}
	}
}
