package manifest

import (
	"slices"
	"strings"
	"testing"
)

func TestDataOwnerDemoRights(t *testing.T) {
	const source = `manifest: 1
id: demo
version: 1.0.0
name: Блокнот
summary: Модуль заметок
kind: storage
license: Apache-2.0
image: ghcr.io/example/demo
instances: many
provides:
  rpc:
    - interface: demo.v1
      methods: [notes.create, notes.get, notes.update]
  events: [demo.created.v1, audit.release.v1]
data: {access: none, owner: true}
storage: {volume: true, database: true, inbox: true}
backup: [volume, database]
ui:
  port: 8080
  pages: [{path: /, title: Блокнот}]
`
	m, err := ParseYAML([]byte(source))
	if err != nil {
		t.Fatal(err)
	}
	demo := Instance{Name: "demo", Manifest: m}
	probe := Instance{Name: "probe-a", Manifest: &Manifest{Storage: Storage{Inbox: true}, Uses: Uses{
		RPC: []RPC{{Interface: "demo.v1", Methods: []string{"notes.create", "notes.get"}}},
	}}}
	all := []Instance{demo, probe}
	rights := Rights(demo, all)
	for _, s := range []string{"evt.demo.created.v1.demo", "evt.audit.release.v1.demo", "rpc.gate.v1.keys", "$O.in-probe-a.>"} {
		if !slices.Contains(rights.Publish, s) {
			t.Errorf("data owner lacks publish permission on %s", s)
		}
	}
	for _, s := range []string{"evt.audit.release.v1.*", "evt.audit.release.v1.probe-a", "rpc.gate.v1.pass.issue", "rpc.gate.v1.pass.service"} {
		if slices.Contains(rights.Publish, s) {
			t.Errorf("data owner has unnecessary publish permission on %s", s)
		}
	}
	if !slices.Contains(rights.Subscribe, "sys.demo.>") || !slices.Contains(rights.Subscribe, "rpc.demo.v1.notes.get.demo") ||
		!slices.Contains(GatePermissions(all).Publish, "sys.demo.canary") ||
		!slices.Contains(Rights(probe, all).Publish, "$O.in-demo.>") {
		t.Fatal("data owner lacks RPC, canary or attachment routes")
	}
	if got := m.EventTypes(); !slices.Equal(got, []string{"audit.release.v1", "demo.created.v1"}) {
		t.Fatalf("unexpected event stream types: %v", got)
	}
	if !slices.Equal(StreamSubjects("audit.release.v1"), []string{"evt.audit.release.v1.*"}) ||
		!slices.Equal(StreamSubjects("demo.created.v1"), []string{"evt.demo.created.v1.*"}) {
		t.Fatal("event streams do not cover the instance's publish subjects")
	}

	for _, bad := range []string{"/../gate/", "//example.com", "/nested//path", "/%2f", "/path?x=1", "/path#x"} {
		invalid := strings.Replace(source, "path: /,", "path: '"+bad+"',", 1)
		if _, err := ParseYAML([]byte(invalid)); err == nil {
			t.Errorf("accepted ambiguous UI path %q", bad)
		}
	}
	for _, bad := range []string{"80", "65536"} {
		invalid := strings.Replace(source, "port: 8080", "port: "+bad, 1)
		if _, err := ParseYAML([]byte(invalid)); err == nil {
			t.Errorf("accepted out-of-range UI port %s", bad)
		}
	}
}
