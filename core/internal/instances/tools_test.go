package instances

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/poznik/alterme/core/internal/manifest"
	"github.com/poznik/alterme/core/internal/store"
	"github.com/poznik/alterme/core/internal/system"
)

func TestSnapshotTools(t *testing.T) {
	makeRow := func(id, extra string) store.Instance {
		mod, err := manifest.ParseYAML([]byte(`manifest: 1
id: ` + id + `
version: 1.0.0
name: Тест
summary: Проверка реестра
license: MIT
image: example.com/test
instances: one
` + extra))
		if err != nil {
			t.Fatal(err)
		}
		data, err := json.Marshal(mod.Raw)
		if err != nil {
			t.Fatal(err)
		}
		return store.Instance{Name: id + "-one", Module: id, Manifest: data,
			ConsentedAt: time.Now(), RightsSHA256: manifest.RightsHash(manifest.Consent(mod)),
			Phase: store.PhaseReady, Desired: store.DesiredRunning}
	}
	bot := makeRow("bot", `kind: assistant
data: {access: pass}
uses: {rpc: [{interface: core.v1, methods: [tools.list]}]}
`)
	raw := makeRow("raw", `kind: storage
data: {access: none, owner: true}
storage: {inbox: true}
provides:
  rpc: [{interface: raw.v1, methods: [records.search, records.thread, records.get]}]
  tools:
    - {name: records.search, description: Поиск, kind: read, input: {type: object}}
    - {name: records.thread, description: Цепочка, kind: read, input: {type: object}}
    - {name: records.get, description: Запись, kind: read, input: {type: object}}
    - {name: records.search, description: Запись, kind: write, input: {type: object}}
`)
	status := func(string) (system.Status, bool) { return system.Status{State: system.StateRunning}, true }
	rows := []store.Instance{bot, raw}
	tools, result := snapshotTools(bot.Name, rows, status)
	if result != "ok" || len(tools) != 2 || tools[0].Name != "records.search" || tools[1].Name != "records.thread" ||
		tools[0].Instance != raw.Name || tools[0].Description != "Поиск" || string(tools[0].Input) != `{"type":"object"}` {
		t.Fatalf("unexpected tools %+v", tools)
	}
	if _, result := snapshotTools(raw.Name, rows, status); result != "denied" {
		t.Fatal("provider received registry")
	}
	for _, known := range []bool{false, true} {
		starting := func(string) (system.Status, bool) { return system.Status{State: system.StateStarting}, known }
		if tools, result := snapshotTools(bot.Name, rows, starting); result != "unavailable" || tools != nil {
			t.Fatal("first heartbeat pending must not clear the registry")
		}
	}
	for _, change := range []func(*store.Instance){
		func(r *store.Instance) { r.Desired = store.DesiredStopped },
		func(r *store.Instance) { r.Phase = "" },
		func(r *store.Instance) { r.RightsSHA256 = "" },
		func(r *store.Instance) { r.ConsentedAt = time.Time{} },
		func(r *store.Instance) { r.Op = store.OpUpdating },
	} {
		rows := []store.Instance{bot, raw}
		change(&rows[1])
		if tools, result := snapshotTools(bot.Name, rows, status); result != "ok" || tools == nil || len(tools) != 0 {
			t.Fatalf("inactive provider leaked %+v", tools)
		}
		change(&rows[0])
		if _, result := snapshotTools(bot.Name, rows, status); result != "denied" {
			t.Fatal("inactive caller received registry")
		}
	}
}
