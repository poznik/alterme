package manifest

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const digest = "@sha256:9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08"

func TestSchemaCopiesMatchContracts(t *testing.T) {
	for copyName, orig := range map[string]string{
		"manifest.schema.json": "../../../contracts/manifest/v1/manifest.schema.json",
		"index.schema.json":    "../../../contracts/catalog/v1/index.schema.json",
	} {
		a, err := schemaFiles.ReadFile("schemas/" + copyName)
		if err != nil {
			t.Fatal(err)
		}
		b, err := os.ReadFile(filepath.FromSlash(orig))
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(a, b) {
			t.Errorf("schemas/%s differs from %s: copy it again", copyName, orig)
		}
	}
}

func TestContractExamples(t *testing.T) {
	root := "../../../contracts/manifest/v1/examples/manifest/"
	for _, kind := range []string{"valid", "invalid"} {
		files, _ := filepath.Glob(root + kind + "/*.yaml")
		if len(files) == 0 {
			t.Fatalf("no %s examples", kind)
		}
		for _, f := range files {
			b, err := os.ReadFile(f)
			if err != nil {
				t.Fatal(err)
			}
			_, err = ParseYAML(b)
			if (err == nil) != (kind == "valid") {
				t.Errorf("%s: err %v", filepath.Base(f), err)
			}
		}
	}
}

func demoYAML(extra string) []byte {
	return []byte(`manifest: 1
id: demo
version: 1.0.0
name: Демо
summary: Проба.
kind: other
license: Apache-2.0
image: ghcr.io/example/alterme-demo
instances: many
data: {access: none}
resources: {memory: 128M, cpu: 0.5}
` + extra)
}

func TestSameAsImage(t *testing.T) {
	inImage, err := ParseYAML(demoYAML(""))
	if err != nil {
		t.Fatal(err)
	}
	catalog, err := Parse([]byte(`{"manifest": 1, "id": "demo", "version": "1.0.0", "name": "Демо",
		"summary": "Проба.", "kind": "other", "license": "Apache-2.0",
		"image": "ghcr.io/example/alterme-demo` + digest + `", "instances": "many",
		"data": {"access": "none"}, "resources": {"memory": "128M", "cpu": 0.5}}`))
	if err != nil {
		t.Fatal(err)
	}
	if err := SameAsImage(catalog, inImage); err != nil {
		t.Fatalf("same manifest: %v", err)
	}
	other, _ := ParseYAML(demoYAML("network: {internet: [example.com]}\n"))
	if err := SameAsImage(catalog, other); err == nil || !strings.Contains(err.Error(), "network") {
		t.Fatalf("extra right: %v", err)
	}
	renamed, _ := ParseYAML(bytes.Replace(demoYAML(""), []byte("alterme-demo"), []byte("alterme-evil"), 1))
	if err := SameAsImage(catalog, renamed); err == nil {
		t.Fatal("another repository passed")
	}
}

func TestParseIndex(t *testing.T) {
	entry := `{"manifest": 1, "id": "demo", "version": "1.0.0", "name": "Демо", "summary": "Проба.",
		"kind": "other", "license": "Apache-2.0", "image": "ghcr.io/example/alterme-demo` + digest + `",
		"instances": "one", "data": {"access": "none"}}`
	idx, err := ParseIndex([]byte(`{"catalog": 1, "modules": [` + entry + `]}`))
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := idx.Find("demo", "1.0.0"); !ok {
		t.Fatal("demo not found")
	}
	for name, body := range map[string]string{
		"twice":     `{"catalog": 1, "modules": [` + entry + `,` + entry + `]}`,
		"no digest": `{"catalog": 1, "modules": [` + strings.Replace(entry, digest, "", 1) + `]}`,
		"bad entry": `{"catalog": 1, "modules": [` + strings.Replace(entry, `"one"`, `"three"`, 1) + `]}`,
		"version":   `{"catalog": 2, "modules": []}`,
	} {
		if _, err := ParseIndex([]byte(body)); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: err %v", name, err)
		}
	}
}

func mustYAML(t *testing.T, id, extra string) *Manifest {
	t.Helper()
	m, err := ParseYAML(bytes.Replace(demoYAML(extra), []byte("id: demo"), []byte("id: "+id), 1))
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func TestInboxRights(t *testing.T) {
	sender := Instance{"sender", mustYAML(t, "sender", "provides: {events: [demo.sent.v1]}\n")}
	receiver := Instance{"receiver", mustYAML(t, "receiver", "uses: {events: [demo.sent.v1]}\n")}
	all := []Instance{sender, receiver}
	for _, inst := range all {
		for _, subject := range Rights(inst, all).Publish {
			if strings.Contains(subject, "OBJ_in-") || strings.HasPrefix(subject, "$O.") {
				t.Errorf("%s has unexpected permission %s", inst.Name, subject)
			}
		}
	}
	if links := Links(sender, all); len(links) != 0 {
		t.Errorf("file links without a receiving bucket: %v", links)
	}

	all[1].Manifest = mustYAML(t, "receiver", "uses: {events: [demo.sent.v1]}\nstorage: {inbox: true}\n")
	pub := Rights(sender, all).Publish
	if !slices.Equal(Links(sender, all), []string{"receiver"}) ||
		!slices.Contains(pub, "$O.in-receiver.>") ||
		!slices.Contains(pub, "$JS.API.STREAM.INFO.OBJ_in-receiver") ||
		slices.Contains(pub, "$JS.API.STREAM.MSG.GET.OBJ_in-receiver") {
		t.Fatalf("sender without an inbox needs write-only access: %v", pub)
	}
}

func TestInboxConsent(t *testing.T) {
	if _, err := ParseYAML(demoYAML("storage: {inbox: 'true'}\n")); err == nil {
		t.Fatal("accepted a non-boolean inbox")
	}
	enabled := mustYAML(t, "demo", "storage: {inbox: true}\n")
	for _, extra := range []string{"", "storage: {inbox: false}\n"} {
		disabled := mustYAML(t, "demo", extra)
		if d := DiffRights(disabled, enabled); !d.NeedsConsent() || d.SameHash || len(d.Added) != 1 || d.Added[0].Kind != "storage" {
			t.Errorf("enabling inbox: %+v", d)
		}
		if d := DiffRights(enabled, disabled); d.NeedsConsent() || d.SameHash || len(d.Removed) != 1 {
			t.Errorf("disabling inbox: %+v", d)
		}
	}
}

func TestRights(t *testing.T) {
	demo := Instance{"demo", mustYAML(t, "demo", `provides:
  rpc: [{interface: demo.v1, methods: [sources.check, records.get]}]
storage: {inbox: true}
uses:
  events: [demo.record.v1]
`)}
	tg := Instance{"tg", mustYAML(t, "tg", `provides:
  events: [demo.record.v1]
storage: {inbox: true}
uses:
  rpc: [{interface: demo.v1, methods: [sources.check]}]
`)}
	lonely := Instance{"lonely", mustYAML(t, "lonely", "storage: {inbox: true}\n")}
	all := []Instance{demo, tg, lonely}

	got := Rights(tg, all)
	for _, want := range []string{
		"evt.demo.record.v1.tg", "rpc.demo.v1.sources.check", "rpc.demo.v1.sources.check.demo",
		"sys.tg.>", "evt.sys.dead-letter.v1.tg", "$O.in-demo.>", "$JS.API.STREAM.INFO.OBJ_in-demo",
		"$JS.API.STREAM.MSG.GET.OBJ_in-tg", "rpc.gate.v1.keys",
	} {
		if !slices.Contains(got.Publish, want) {
			t.Errorf("tg cannot publish %s", want)
		}
	}
	for _, never := range []string{
		"rpc.demo.v1.records.get", "rpc.demo.v1.records.get.demo", "evt.demo.record.v1.demo",
		"sys.demo.>", "$O.in-lonely.>", "$JS.API.STREAM.MSG.GET.OBJ_in-demo", ">",
	} {
		if slices.Contains(got.Publish, never) {
			t.Errorf("tg can publish %s", never)
		}
	}
	if !slices.Equal(got.Subscribe, []string{"_INBOX.tg.>", "sys.tg.>"}) {
		t.Errorf("tg subscribe: %v", got.Subscribe)
	}

	got = Rights(demo, all)
	for _, want := range []string{
		"rpc.demo.v1.sources.check demo.v1", "rpc.demo.v1.sources.check.demo",
		"rpc.demo.v1.records.get demo.v1", "rpc.demo.v1.records.get.demo",
	} {
		if !slices.Contains(got.Subscribe, want) {
			t.Errorf("demo cannot subscribe %s", want)
		}
	}
	for _, want := range []string{
		"$JS.API.CONSUMER.MSG.NEXT.DEMO_RECORD_V1.demo--demo-record-v1", "$JS.ACK.DEMO_RECORD_V1.demo--demo-record-v1.>",
		"$O.in-tg.>",
	} {
		if !slices.Contains(got.Publish, want) {
			t.Errorf("demo cannot publish %s", want)
		}
	}
	for _, p := range append(got.Publish, got.Subscribe...) {
		if strings.Contains(p, "*") || (strings.HasSuffix(p, ">") && !strings.HasSuffix(p, ".>")) {
			t.Errorf("wildcard right %q", p)
		}
	}

	if l := Links(lonely, all); len(l) != 0 {
		t.Errorf("lonely links: %v", l)
	}
	if l := Links(demo, all); !slices.Equal(l, []string{"tg"}) {
		t.Errorf("demo links: %v", l)
	}
}

func TestAllMethodsOfProviders(t *testing.T) {
	demo := Instance{"demo", mustYAML(t, "demo", "provides:\n  rpc: [{interface: demo.v1, methods: [a, b]}]\n")}
	user := Instance{"user", mustYAML(t, "user", "uses:\n  rpc: [{interface: demo.v1}]\n")}
	got := Rights(user, []Instance{demo, user})
	for _, want := range []string{"rpc.demo.v1.a", "rpc.demo.v1.a.demo", "rpc.demo.v1.b.demo"} {
		if !slices.Contains(got.Publish, want) {
			t.Errorf("user cannot publish %s", want)
		}
	}
}

func TestIngestRights(t *testing.T) {
	collector := strings.Replace(string(demoYAML(`provides:
  events: [raw.record.v1]
uses:
  rpc: [{interface: raw.v1, methods: [sources.check]}]
`)), "kind: other", "kind: collector", 1)
	raw := strings.NewReplacer("id: demo", "id: raw", "instances: many", "instances: one",
		"access: none", "access: none, owner: true").Replace(string(demoYAML(`provides:
  rpc: [{interface: raw.v1, methods: [sources.check, receipts.get, records.get]}]
uses:
  events: [raw.record.v1]
storage: {inbox: true}
`)))
	parse := func(name, doc string) Instance {
		t.Helper()
		m, err := ParseYAML([]byte(doc))
		if err != nil {
			t.Fatal(err)
		}
		return Instance{name, m}
	}
	writer := parse("writer", collector)
	owner := parse("archive", raw)
	readDoc := string(demoYAML("uses: {rpc: [{interface: raw.v1}]}"))
	reader := parse("reader", strings.Replace(readDoc, "access: none", "access: pass", 1))
	blocked := parse("blocked", readDoc)
	all := []Instance{writer, owner, reader, blocked}
	checkRPC := func(rights []string, want ...string) {
		t.Helper()
		var got []string
		for _, subject := range rights {
			if strings.HasPrefix(subject, "rpc.raw.v1.") {
				got = append(got, subject)
			}
		}
		if !slices.Equal(got, want) {
			t.Errorf("raw RPC rights = %v, want %v", got, want)
		}
	}
	pub := Rights(writer, all).Publish
	checkRPC(pub, "rpc.raw.v1.sources.check._from.writer")
	if !slices.Contains(pub, "evt.raw.record.v1.writer") || !slices.Contains(pub, "$O.in-archive.>") {
		t.Errorf("missing collector rights: %v", pub)
	}
	checkRPC(Rights(owner, all).Subscribe, "rpc.raw.v1.receipts.get._from.* raw.v1",
		"rpc.raw.v1.records.get raw.v1", "rpc.raw.v1.records.get.archive", "rpc.raw.v1.sources.check._from.* raw.v1")
	checkRPC(Rights(reader, all).Publish, "rpc.raw.v1.records.get", "rpc.raw.v1.records.get.archive")
	checkRPC(Rights(blocked, all).Publish)
	for _, inst := range all {
		if Rights(inst, all).AllowResponses {
			t.Fatalf("unrestricted responses for %s", inst.Name)
		}
	}
	replies := Rights(owner, all).Publish
	for _, inbox := range []string{"_INBOX.core.>", "_INBOX.gate.>", "_INBOX.writer.>", "_INBOX.reader.>"} {
		if !slices.Contains(replies, inbox) {
			t.Errorf("missing reply permission %s", inbox)
		}
	}
	if slices.Contains(replies, "_INBOX.blocked.>") || slices.Contains(pub, "_INBOX.reader.>") {
		t.Error("unexpected reply permission")
	}
	// A dotted method must not recreate an addressed call. Likewise a
	// provider named "check" must not turn "sources" into "sources.check".
	alias := parse("alias", strings.Replace(string(demoYAML("uses: {rpc: [{interface: raw.v1, methods: [receipts.get.archive, sources]}]}")), "access: none", "access: pass", 1))
	short := parse("check", strings.Replace(raw, "records.get", "sources", 1))
	checkRPC(Rights(alias, []Instance{alias, short}).Publish, "rpc.raw.v1.sources")

	for _, tc := range []struct{ doc, old, replacement string }{
		{collector, "access: none", "access: pass"},
		{collector, "access: none", "access: service"},
		{collector, ", methods: [sources.check]", ""},
		{collector, "sources.check", "sources.check, records.get"},
		{collector, "sources.check", "sources.check._from.other"},
		{collector, "uses:", "uses:\n  events: [raw.record.v1]"},
		{collector, "kind: collector", "kind: other"},
		{raw, "id: raw", "id: other"},
		{raw, "instances: one", "instances: many"},
		{raw, "owner: true", "owner: false"},
		{raw, "inbox: true", "inbox: false"},
		{raw, "kind: other", "kind: collector"},
	} {
		doc := strings.Replace(tc.doc, tc.old, tc.replacement, 1)
		if _, err := ParseYAML([]byte(doc)); !errors.Is(err, ErrInvalid) {
			t.Errorf("replacing %q with %q: %v", tc.old, tc.replacement, err)
		}
	}
	for _, extra := range []string{
		"uses: {events: [raw.record.v1]}",
		"provides: {events: [raw.record.v1]}",
		"provides: {rpc: [{interface: raw.v1, methods: [records.get]}]}",
		"uses: {rpc: [{interface: raw.v1, methods: [receipts.get]}]}",
	} {
		if _, err := ParseYAML(demoYAML(extra)); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: %v", extra, err)
		}
	}
}

func TestConsent(t *testing.T) {
	m := mustYAML(t, "demo", "network: {internet: [example.com]}\nstorage: {database: true}\n")
	lines := Consent(m)
	text := ""
	for _, l := range lines {
		text += l.Text + "\n"
	}
	for _, want := range []string{"интернет; заявлено: example.com", "Адреса пока не ограничиваются", "база данных"} {
		if !strings.Contains(text, want) {
			t.Errorf("consent lacks %q:\n%s", want, text)
		}
	}
	if RightsHash(lines) != RightsHash(Consent(m)) {
		t.Fatal("hash not stable")
	}
	if RightsHash(lines) == RightsHash(Consent(mustYAML(t, "demo", ""))) {
		t.Fatal("hash ignores the internet")
	}
}

func TestConfigurableMailHostConsent(t *testing.T) {
	open := mustYAML(t, "mail", "network: {internet: ['*']}\n")
	restricted := mustYAML(t, "mail", "network: {internet: [imap.example.com]}\n")
	if !DiffRights(restricted, open).NeedsConsent() {
		t.Fatal("a configurable host must require fresh consent")
	}
	found := false
	for _, line := range Consent(open) {
		if strings.Contains(line.Text, "без ограничения адресов") {
			found = true
		}
	}
	if !found {
		t.Fatal("unrestricted network access missing from consent")
	}
	if _, err := ParseYAML(demoYAML("network: {internet: ['*', imap.example.com]}\n")); err == nil {
		t.Fatal("cannot mix unrestricted access and a domain list")
	}
}

func TestInstanceNames(t *testing.T) {
	for name, ok := range map[string]bool{
		"demo": true, "demo-2": true, "a": true, "core": false, "sys": false, "gate": false, "Demo": false,
		"demo--x": false, "-demo": false, "2demo": false, "a234567890123456789012345": false,
	} {
		if err := ValidInstanceName(name); (err == nil) != ok {
			t.Errorf("%q: err %v", name, err)
		}
	}
}

func TestNames(t *testing.T) {
	if StreamName("raw.record.v1") != "RAW_RECORD_V1" || ConsumerName("summary", "raw.stored.v1") != "summary--raw-stored-v1" {
		t.Fatal("names differ from the bus contract")
	}
}

func mustYAMLWithData(t *testing.T, id, dataLine, extra string) *Manifest {
	t.Helper()
	src := bytes.Replace(demoYAML(extra), []byte("id: demo"), []byte("id: "+id), 1)
	src = bytes.Replace(src, []byte("data: {access: none}"), []byte(dataLine), 1)
	m, err := ParseYAML(src)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func TestGateRightsAndPermissions(t *testing.T) {
	passMod := Instance{"assistant", mustYAMLWithData(t, "assistant", "data: {access: pass}", "")}
	svcMod := Instance{"summary", mustYAMLWithData(t, "summary", "data: {access: service}", "")}
	chanMod := Instance{"tg", mustYAML(t, "tg", "provides:\n  rpc: [{interface: channel.v1, methods: [capabilities]}]\n")}
	ownerMod := Instance{"raw", mustYAMLWithData(t, "raw", "data: {access: none, owner: true}", "")}
	all := []Instance{passMod, svcMod, chanMod, ownerMod}

	if got := Rights(passMod, all); !slices.Contains(got.Publish, "rpc.gate.v1.pass.issue") || !slices.Contains(got.Publish, "rpc.gate.v1.places.list") || slices.Contains(got.Publish, "rpc.gate.v1.pass.service") {
		t.Fatalf("passMod gate rights: %v", got.Publish)
	}
	if got := Rights(svcMod, all); !slices.Contains(got.Publish, "rpc.gate.v1.pass.service") || slices.Contains(got.Publish, "rpc.gate.v1.pass.issue") {
		t.Fatalf("svcMod gate rights: %v", got.Publish)
	}
	if got := Rights(chanMod, all); !slices.Contains(got.Publish, "rpc.gate.v1.places.list") || slices.Contains(got.Publish, "rpc.gate.v1.pass.issue") {
		t.Fatalf("chanMod gate rights: %v", got.Publish)
	}
	gatePerms := GatePermissions(all)
	if !slices.Contains(gatePerms.Publish, "sys.raw.canary") || slices.Contains(gatePerms.Publish, "sys.summary.canary") {
		t.Fatalf("gate canary publish rights: %v", gatePerms.Publish)
	}
	if !slices.Contains(gatePerms.Publish, "evt.audit.pass.v1.gate") || !slices.Contains(gatePerms.Publish, "rpc.core.v1.instances.list") {
		t.Fatalf("gate audit/core rights: %v", gatePerms.Publish)
	}
	if !slices.Contains(gatePerms.Subscribe, "_INBOX.gate.>") || !slices.Contains(gatePerms.Subscribe, "rpc.gate.v1.pass.issue gate.v1") {
		t.Fatalf("gate subscribe rights: %v", gatePerms.Subscribe)
	}
}

func TestBackupHelpersAndSemverAndDiffRights(t *testing.T) {
	m1 := mustYAML(t, "demo", "storage: {volume: true, database: true}\nbackup: [volume]\n")
	if !m1.BackupVolume() || m1.BackupDatabase() {
		t.Fatalf("backup helpers = vol:%v db:%v", m1.BackupVolume(), m1.BackupDatabase())
	}
	m2 := mustYAML(t, "demo", "storage: {volume: true, database: true}\nbackup: [volume, database]\n")
	if !m2.BackupVolume() || !m2.BackupDatabase() {
		t.Fatalf("backup helpers m2 = vol:%v db:%v", m2.BackupVolume(), m2.BackupDatabase())
	}

	for _, tc := range []struct {
		a, b string
		want int
	}{
		{"1.0.0", "1.1.0", -1},
		{"1.1.0", "2.0.0", -1},
		{"1.10.0", "1.2.0", 1},
		{"2.0.0-rc.1", "2.0.0", -1},
		{"1.0.0", "1.0.0", 0},
	} {
		got, err := CompareSemver(tc.a, tc.b)
		if err != nil || got != tc.want {
			t.Errorf("CompareSemver(%q, %q) = %d, %v (want %d)", tc.a, tc.b, got, err, tc.want)
		}
	}

	v10 := mustYAML(t, "demo", "provides:\n  events: [demo.created.v1]\n")
	v11 := mustYAML(t, "demo", "provides:\n  events: [demo.created.v1]\n")
	v11.Version = "1.1.0"
	d1 := DiffRights(v10, v11)
	if d1.NeedsConsent() || !d1.SameHash || len(d1.Added) != 0 {
		t.Fatalf("1.0->1.1 diff = %+v", d1)
	}

	v20 := mustYAML(t, "demo", "provides:\n  events: [demo.created.v1, demo.updated.v1]\n")
	v20.Version = "2.0.0"
	d2 := DiffRights(v11, v20)
	if !d2.NeedsConsent() || !d2.Expanded || !d2.MajorBump || len(d2.Added) != 1 {
		t.Fatalf("1.1->2.0 diff = %+v", d2)
	}

	// Narrowing rights within same major version does not require re-consent.
	v12 := mustYAML(t, "demo", "provides:\n  events: [demo.created.v1]\n")
	v12.Version = "1.2.0"
	v12Wide := mustYAML(t, "demo", "provides:\n  events: [demo.created.v1, demo.updated.v1]\n")
	v12Wide.Version = "1.1.0"
	d3 := DiffRights(v12Wide, v12)
	if d3.NeedsConsent() || d3.Expanded || len(d3.Removed) != 1 {
		t.Fatalf("narrowing diff = %+v", d3)
	}
}

func TestFormConsent(t *testing.T) {
	parse := func(extra string) *Manifest {
		t.Helper()
		m, err := ParseYAML(demoYAML("ui: {port: 8080, pages: [{path: /sources, title: Page" + extra + "}]}"))
		if err != nil {
			t.Fatal(err)
		}
		return m
	}
	old := parse("")
	if old.UI.Pages[0].Form || !DiffRights(old, parse(", form: false")).SameHash {
		t.Fatal("pages should be read-only by default")
	}
	diff := DiffRights(old, parse(", form: true"))
	if !diff.NeedsConsent() || len(diff.Added) != 1 || !strings.Contains(diff.Added[0].Text, "/sources") {
		t.Fatalf("missing form consent: %+v", diff)
	}
}
