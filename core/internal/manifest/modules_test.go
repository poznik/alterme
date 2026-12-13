package manifest

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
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

// The knowledge builder reads the raw journal and writes knowledge with its service
// pass, and calls the model through the router for live letters and history jobs.
func TestKnowledgeBuilderManifestRights(t *testing.T) {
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
	builder := Instance{"builder", load("knowledge-builder")}
	all := []Instance{
		{"raw", load("raw")}, {"knowledge", load("knowledge")}, {"router", load("ai-router")}, builder,
	}
	got := Rights(builder, all)
	for _, s := range []string{
		"rpc.raw.v1.records.since",
		"rpc.raw.v1.records.open",
		"rpc.knowledge.v1.items.upsert",
		"rpc.gate.v1.pass.service",
		"rpc.llm.v1.complete._from.builder.knowledge.extract",
		"rpc.llm.v1.submit._from.builder.knowledge.import",
		"rpc.llm.v1.result._from.builder.knowledge.import",
	} {
		if !slices.Contains(got.Publish, s) {
			t.Errorf("builder cannot publish %s: %v", s, got.Publish)
		}
	}
	for _, s := range []string{
		"rpc.llm.v1.submit._from.builder.knowledge.extract",
		"rpc.llm.v1.complete._from.builder.knowledge.import",
		"rpc.knowledge.v1.items.edit",
	} {
		if slices.Contains(got.Publish, s) {
			t.Errorf("builder may publish %s", s)
		}
	}
}

// The calendar collector is an ordinary collector: sources, receipts and records only.
func TestCalendarCollectorManifestRights(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "..", "..", "modules", "collector-caldav", "alterme.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	m, err := ParseYAML(b)
	if err != nil {
		t.Fatal(err)
	}
	got := Rights(Instance{"calendar-a", m}, []Instance{{"calendar-a", m}})
	for _, s := range []string{
		"evt.raw.record.v1.calendar-a",
		"rpc.raw.v1.sources.check._from.calendar-a",
		"rpc.raw.v1.receipts.get._from.calendar-a",
	} {
		if !slices.Contains(got.Publish, s) {
			t.Errorf("collector cannot publish %s: %v", s, got.Publish)
		}
	}
	for _, s := range got.Publish {
		if strings.HasPrefix(s, "rpc.raw.v1.records.") || s == "rpc.gate.v1.pass.service" {
			t.Errorf("collector may publish %s", s)
		}
	}
}
