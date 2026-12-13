package manifest

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// The knowledge manifest in the repository is valid and gets the rights decisions
// 125 and 131 rely on: a service pass, raw revisions and the button endpoint.
func TestKnowledgeManifestRights(t *testing.T) {
	load := func(name string) *Manifest {
		t.Helper()
		b, err := os.ReadFile(filepath.Join("..", "..", "..", "modules", name, "alterme.yaml"))
		if err != nil {
			t.Fatal(err)
		}
		m, err := ParseYAML(b)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		return m
	}
	raw := Instance{"raw", load("raw")}
	knowledge := Instance{"knowledge", load("knowledge")}
	all := []Instance{raw, knowledge}

	got := Rights(knowledge, all)
	for _, s := range []string{"rpc.raw.v1.sources.revisions", "rpc.gate.v1.pass.service"} {
		if !slices.Contains(got.Publish, s) {
			t.Errorf("knowledge cannot publish %s: %v", s, got.Publish)
		}
	}
	for _, s := range []string{"rpc.button.v1.press.knowledge", "rpc.knowledge.v1.items.offer knowledge.v1"} {
		if !slices.Contains(got.Subscribe, s) {
			t.Errorf("knowledge does not subscribe %s: %v", s, got.Subscribe)
		}
	}
	if !slices.Contains(Rights(raw, all).Subscribe, "rpc.raw.v1.sources.revisions raw.v1") {
		t.Error("raw does not answer sources.revisions")
	}
}
