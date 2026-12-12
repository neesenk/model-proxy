package routing

import (
	"testing"

	configdomain "model-proxy/internal/config"
)

func TestResolverExpand(t *testing.T) {
	r := NewResolver(map[string][]string{"pool": {"pool#a", "pool#b"}})

	pooled := r.Expand(configdomain.RouteTarget{Provider: "pool", Model: "m", Priority: 2, Protocol: "openai"})
	if len(pooled) != 2 {
		t.Fatalf("Expand(pool) len = %d, want 2", len(pooled))
	}
	if pooled[0].Provider != "pool#a" || pooled[1].Provider != "pool#b" {
		t.Fatalf("Expand(pool) = %+v, want pool#a and pool#b", pooled)
	}
	for _, rt := range pooled {
		if rt.Model != "m" || rt.Priority != 2 || rt.Protocol != "openai" {
			t.Fatalf("Expand(pool) lost target fields: %+v", rt)
		}
	}

	single := r.Expand(configdomain.RouteTarget{Provider: "solo", Model: "m2"})
	if len(single) != 1 || single[0].Provider != "solo" || single[0].Model != "m2" {
		t.Fatalf("Expand(solo) = %+v, want [{solo m2}]", single)
	}
}
