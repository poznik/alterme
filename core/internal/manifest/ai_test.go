package manifest

import (
	"slices"
	"strings"
	"testing"
)

func TestModelPermissions(t *testing.T) {
	load := func(name, doc string) Instance {
		t.Helper()
		m, err := ParseYAML([]byte(doc))
		if err != nil {
			t.Fatal(err)
		}
		return Instance{name, m}
	}
	client := load("chat", string(demoYAML(`uses:
  ai:
    - {op: assistant.chat, kind: llm, mode: sync}
    - {op: assistant.summary, kind: llm, mode: job}
    - {op: assistant.voice, kind: stt}
`)))
	routerDoc := string(demoYAML(`provides:
  rpc: [{interface: llm.v1, methods: [complete, submit, result]}]
uses:
  rpc: [{interface: llm-provider.v1, methods: [complete]}]
`))
	routerDoc = strings.NewReplacer("id: demo", "id: ai-router", "kind: other", "kind: ai", "instances: many", "instances: one").Replace(routerDoc)
	router := load("router", routerDoc)
	connector := load("model-a", string(demoYAML("provides: {rpc: [{interface: llm-provider.v1, methods: [complete, status]}]}")))
	other := load("other", string(demoYAML("")))
	all := []Instance{client, router, connector, other}
	check := func(subjects []string, want ...string) {
		t.Helper()
		var got []string
		for _, subject := range subjects {
			if strings.HasPrefix(subject, "rpc.llm") {
				got = append(got, subject)
			}
		}
		if !slices.Equal(got, want) {
			t.Errorf("model subjects %v, want %v", got, want)
		}
	}
	check(Rights(client, all).Publish,
		"rpc.llm.v1.complete._from.chat.assistant.chat",
		"rpc.llm.v1.result._from.chat.assistant.summary",
		"rpc.llm.v1.submit._from.chat.assistant.summary")
	check(Rights(other, all).Publish)
	before := load("chat", string(demoYAML("uses: {ai: [{op: assistant.chat, kind: llm, mode: job}]}")))
	after := load("chat", string(demoYAML("uses: {ai: [{op: assistant.chat, kind: llm}]}")))
	if !DiffRights(before.Manifest, after.Manifest).NeedsConsent() {
		t.Fatal("adding permission to call a language model needs consent")
	}
	r := Rights(router, all)
	check(r.Subscribe,
		"rpc.llm.v1.complete._from.*.> llm.v1",
		"rpc.llm.v1.result._from.*.> llm.v1",
		"rpc.llm.v1.submit._from.*.> llm.v1")
	if !slices.Contains(r.Publish, "_INBOX.chat.>") {
		t.Error("router cannot answer a job caller")
	}
	jobOnly := load("batch", string(demoYAML("uses: {ai: [{op: knowledge.extract, kind: llm, mode: job}]}")))
	if !slices.Contains(Rights(router, append(all, jobOnly)).Publish, "_INBOX.batch.>") {
		t.Error("router cannot answer a caller with only job operations")
	}
	if _, err := ParseYAML([]byte(strings.Replace(routerDoc, "methods: [complete, submit, result]", "methods: [submit]", 1))); err == nil {
		t.Error("router without complete accepted")
	}
	check(r.Publish, "rpc.llm-provider.v1.complete.model-a")
	c := Rights(connector, all)
	check(c.Subscribe, "rpc.llm-provider.v1.complete.model-a", "rpc.llm-provider.v1.status.model-a")
	if !slices.Contains(r.Publish, "_INBOX.chat.>") || !slices.Contains(c.Publish, "_INBOX.router.>") ||
		slices.Contains(c.Publish, "_INBOX.chat.>") || slices.Contains(r.Publish, "_INBOX.other.>") {
		t.Errorf("unexpected reply permissions: %v / %v", r.Publish, c.Publish)
	}
	for _, spec := range []string{
		"uses: {rpc: [{interface: llm.v1, methods: [complete]}]}",
		"uses: {rpc: [{interface: llm-provider.v1}]}",
		"provides: {rpc: [{interface: llm.v1, methods: [complete]}]}",
		"uses: {ai: [{op: 'assistant.*', kind: llm}]}",
	} {
		if _, err := ParseYAML(demoYAML(spec)); err == nil {
			t.Errorf("accepted %s", spec)
		}
	}
}
