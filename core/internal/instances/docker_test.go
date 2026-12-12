//go:build docker

package instances

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/api/types/network"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nkeys"

	"github.com/poznik/alterme/core/internal/docker"
	"github.com/poznik/alterme/core/internal/manifest"
	"github.com/poznik/alterme/core/internal/natsconf"
	"github.com/poznik/alterme/core/internal/store"
	"github.com/poznik/alterme/core/internal/system"
)

func dockerClient(t *testing.T) *docker.Client {
	t.Helper()
	sock := os.Getenv("DOCKER_SOCKET")
	if sock == "" {
		sock = "/var/run/docker.sock"
	}
	if _, err := os.Stat(sock); err != nil {
		t.Skipf("no Docker socket: %v", err)
	}
	d, err := docker.New("unix://" + sock)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func ensureDockerImage(t *testing.T, ctx context.Context, d *docker.Client, ref string) {
	t.Helper()
	ok, err := d.ImageExists(ctx, ref)
	if err != nil {
		t.Fatal(err)
	}
	if !ok {
		if err := d.ImagePull(ctx, ref); err != nil {
			t.Fatal(err)
		}
	}
}

type natsViolationTracker struct {
	mu   sync.Mutex
	errs []error
}

func (v *natsViolationTracker) handler(_ *nats.Conn, _ *nats.Subscription, err error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.errs = append(v.errs, err)
}

func (v *natsViolationTracker) count() int {
	v.mu.Lock()
	defer v.mu.Unlock()
	return len(v.errs)
}

func connectModuleNATS(t *testing.T, url, instance string, u store.NATSUser) (*nats.Conn, *natsViolationTracker) {
	t.Helper()
	kp, err := nkeys.FromSeed(u.Seed)
	if err != nil {
		t.Fatal(err)
	}
	tr := &natsViolationTracker{}
	opts := []nats.Option{
		nats.Nkey(u.PublicKey, kp.Sign),
		nats.Timeout(3 * time.Second),
		nats.NoReconnect(),
		nats.ErrorHandler(tr.handler),
	}
	if instance != "" {
		opts = append(opts, nats.CustomInboxPrefix("_INBOX."+instance))
	}
	nc, err := nats.Connect(url, opts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(nc.Close)
	return nc, tr
}

func expectPermViolation(t *testing.T, nc *nats.Conn, tr *natsViolationTracker, label string, fn func() error) {
	t.Helper()
	before := tr.count()
	err := fn()
	if errors.Is(err, nats.ErrPermissionViolation) {
		return
	}
	if err != nil {
		t.Fatalf("%s: %v", label, err)
	}
	if err := nc.FlushTimeout(2 * time.Second); err != nil {
		t.Fatalf("%s: %v", label, err)
	}
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if tr.count() > before {
			tr.mu.Lock()
			err := tr.errs[before]
			tr.mu.Unlock()
			if !errors.Is(err, nats.ErrPermissionViolation) {
				t.Fatalf("%s: %v", label, err)
			}
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("%s: expected NATS permission violation, but succeeded", label)
}

func TestDockerNATSIsolation(t *testing.T) {
	d := dockerClient(t)
	ctx := context.Background()
	ensureDockerImage(t, ctx, d, system.NATSImage.Ref())

	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "core.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	now := time.Now().UTC()
	if _, err := natsconf.EnsureUsers(ctx, st, now); err != nil {
		t.Fatal(err)
	}
	usersMap := map[string]store.NATSUser{}
	for _, instName := range []string{"a", "b", "c", "first", "second", "archive"} {
		u, err := natsconf.NewUser(natsconf.ModuleUser(instName), natsconf.AccountApp, now)
		if err != nil {
			t.Fatal(err)
		}
		if err := st.PutNATSUser(ctx, u); err != nil {
			t.Fatal(err)
		}
		usersMap[instName] = u
	}

	manA, _ := manifest.ParseYAML([]byte(`manifest: 1
id: mod-a
version: 1.0.0
name: Mod A
summary: A
kind: other
license: Apache-2.0
image: ghcr.io/example/a
instances: many
provides:
  events: [demo.said.v1]
uses:
  rpc: [{interface: ping.v1, methods: [say]}]
data: {access: none}
`))
	manB, _ := manifest.ParseYAML([]byte(`manifest: 1
id: mod-b
version: 1.0.0
name: Mod B
summary: B
kind: other
license: Apache-2.0
image: ghcr.io/example/b
instances: many
provides:
  rpc: [{interface: ping.v1, methods: [say]}]
uses:
  events: [demo.said.v1]
data: {access: none}
storage: {inbox: true}
`))
	manC, _ := manifest.ParseYAML([]byte(`manifest: 1
id: mod-c
version: 1.0.0
name: Mod C
summary: C
kind: other
license: Apache-2.0
image: ghcr.io/example/c
instances: many
data: {access: none}
`))
	collector, err := manifest.ParseYAML([]byte(`manifest: 1
id: demo
version: 1.0.0
name: Demo
summary: Demo
kind: collector
license: Apache-2.0
image: ghcr.io/example/demo
instances: many
provides: {events: [raw.record.v1]}
uses: {rpc: [{interface: raw.v1, methods: [sources.check, receipts.get]}]}
data: {access: none}
`))
	if err != nil {
		t.Fatal(err)
	}
	archive, err := manifest.ParseYAML([]byte(`manifest: 1
id: raw
version: 1.0.0
name: Raw
summary: Raw
kind: storage
license: Apache-2.0
image: ghcr.io/example/raw
instances: one
provides: {rpc: [{interface: raw.v1, methods: [sources.check, receipts.get, records.get]}]}
uses: {events: [raw.record.v1]}
data: {access: none, owner: true}
storage: {inbox: true}
`))
	if err != nil {
		t.Fatal(err)
	}
	all := []manifest.Instance{
		{Name: "a", Manifest: manA},
		{Name: "b", Manifest: manB},
		{Name: "c", Manifest: manC},
		{Name: "first", Manifest: collector},
		{Name: "second", Manifest: collector},
		{Name: "archive", Manifest: archive},
	}
	perms := map[string]manifest.Permissions{}
	for _, self := range all {
		perms[natsconf.ModuleUser(self.Name)] = manifest.Rights(self, all)
	}

	users, _ := st.NATSUsers(ctx)
	confDir := t.TempDir()
	if err := os.Chmod(confDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := natsconf.Write(confDir, natsconf.Render(users, natsconf.DefaultSettings, perms)); err != nil {
		t.Fatal(err)
	}

	cname := "alterme-inst-natstest"
	_ = d.ContainerRemove(ctx, cname, true)
	t.Cleanup(func() { _ = d.ContainerRemove(context.Background(), cname, true) })
	_, err = d.ContainerCreate(ctx, cname, container.CreateRequest{
		Config: &container.Config{
			Image: system.NATSImage.Ref(),
			Cmd:   []string{"-c", "/etc/nats/" + natsconf.FileName},
		},
		HostConfig: &container.HostConfig{
			Mounts: []mount.Mount{
				{Type: mount.TypeBind, Source: confDir, Target: "/etc/nats", ReadOnly: true},
				{Type: mount.TypeTmpfs, Target: "/data"},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.ContainerStart(ctx, cname); err != nil {
		t.Fatal(err)
	}
	info, err := d.ContainerInspect(ctx, cname)
	if err != nil {
		t.Fatal(err)
	}
	ep := info.NetworkSettings.Networks["bridge"]
	if ep == nil || !ep.IPAddress.IsValid() {
		t.Fatalf("no bridge ip: %+v", info.NetworkSettings.Networks)
	}
	url := "nats://" + ep.IPAddress.String() + ":4222"

	coreUser, _ := natsconf.User(users, natsconf.UserCore)
	var coreNC *nats.Conn
	for i := 0; i < 50; i++ {
		kp, _ := nkeys.FromSeed(coreUser.Seed)
		coreNC, err = nats.Connect(url, nats.Nkey(coreUser.PublicKey, kp.Sign), nats.CustomInboxPrefix("_INBOX.core"), nats.Timeout(2*time.Second))
		if err == nil {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if err != nil {
		t.Fatalf("core connect: %v", err)
	}
	defer coreNC.Close()

	for _, inst := range all {
		if err := ensureInstanceBus(ctx, coreNC, inst.Name, inst.Manifest); err != nil {
			t.Fatalf("ensureInstanceBus %s: %v", inst.Name, err)
		}
	}

	ncA, trA := connectModuleNATS(t, url, "a", usersMap["a"])
	ncB, trB := connectModuleNATS(t, url, "b", usersMap["b"])
	ncC, trC := connectModuleNATS(t, url, "c", usersMap["c"])

	// Forbidden actions for a and c.
	expectPermViolation(t, ncA, trA, "a publish evt for b", func() error {
		return ncA.Publish("evt.demo.said.v1.b", []byte("{}"))
	})
	expectPermViolation(t, ncA, trA, "a publish sys for b", func() error {
		return ncA.Publish("sys.b.health", []byte("{}"))
	})
	expectPermViolation(t, ncA, trA, "a publish rpc to unlinked c", func() error {
		return ncA.Publish("rpc.ping.v1.say.c", []byte("{}"))
	})
	expectPermViolation(t, ncA, trA, "a subscribe foreign inbox", func() error {
		_, err := ncA.SubscribeSync("_INBOX.b.>")
		return err
	})
	expectPermViolation(t, ncA, trA, "a subscribe b rpc", func() error {
		_, err := ncA.SubscribeSync("rpc.ping.v1.say.b")
		return err
	})
	jsA, err := ncA.JetStream()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := jsA.AddStream(&nats.StreamConfig{Name: "EVIL", Subjects: []string{"evil.*"}}); err == nil {
		t.Fatal("a created a JetStream stream")
	}
	if storeB, err := jsA.ObjectStore("in-b"); err == nil {
		if _, gerr := storeB.GetInfo("anything"); gerr == nil {
			t.Fatal("a read foreign bucket in-b")
		}
	}
	expectPermViolation(t, ncC, trC, "unlinked c write to in-b", func() error {
		return ncC.Publish("$O.in-b.M.test", []byte("{}"))
	})

	// Allowed actions from the rights table.
	subRPC, err := ncB.Subscribe("rpc.ping.v1.say.b", func(msg *nats.Msg) {
		_ = msg.Respond([]byte(`{"ok":true}`))
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = subRPC.Unsubscribe() }()
	if err := ncB.FlushTimeout(2 * time.Second); err != nil {
		t.Fatal(err)
	}
	if resp, err := ncA.Request("rpc.ping.v1.say.b", []byte("{}"), 2*time.Second); err != nil || string(resp.Data) != `{"ok":true}` {
		t.Fatalf("allowed rpc failed: %v", err)
	}

	if _, err := jsA.Publish("evt.demo.said.v1.a", []byte(`{"hi":1}`)); err != nil {
		t.Fatalf("allowed event publish: %v", err)
	}
	jsB, err := ncB.JetStream()
	if err != nil {
		t.Fatal(err)
	}
	subEvt, err := jsB.PullSubscribe("evt.demo.said.v1.*", manifest.ConsumerName("b", "demo.said.v1"), nats.Bind("DEMO_SAID_V1", manifest.ConsumerName("b", "demo.said.v1")))
	if err != nil {
		t.Fatalf("allowed consumer bind: %v", err)
	}
	msgs, err := subEvt.Fetch(1, nats.MaxWait(2*time.Second))
	if err != nil || len(msgs) != 1 {
		t.Fatalf("allowed event fetch: %v len=%d", err, len(msgs))
	}
	_ = msgs[0].AckSync()

	// a puts an object into in-b (chunks + meta), b reads it.
	objID := "01000000000000000000000001"
	nuid := "testnuid123"
	payload := []byte("hello-bucket")
	sum := sha256.Sum256(payload)
	if _, err := jsA.Publish("$O.in-b.C."+nuid, payload); err != nil {
		t.Fatalf("a put chunk: %v", err)
	}
	metaJSON := fmt.Sprintf(`{"name":%q,"bucket":"in-b","nuid":%q,"size":%d,"chunks":1,"digest":%q}`,
		objID, nuid, len(payload), "SHA-256="+base64.URLEncoding.EncodeToString(sum[:]))
	metaSubj := "$O.in-b.M." + base64.URLEncoding.EncodeToString([]byte(objID))
	if _, err := jsA.Publish(metaSubj, []byte(metaJSON)); err != nil {
		t.Fatalf("a put meta: %v", err)
	}
	ownStoreB, err := jsB.ObjectStore("in-b")
	if err != nil {
		t.Fatalf("b open own bucket: %v", err)
	}
	gotObj, err := ownStoreB.GetBytes(objID)
	if err != nil || string(gotObj) != string(payload) {
		t.Fatalf("b read own bucket: %q %v", gotObj, err)
	}
	if trB.count() != 0 {
		t.Fatalf("unexpected violations on b: %v", trB.errs)
	}
	t.Run("collectors", func(t *testing.T) { testCollectorIsolation(t, url, usersMap) })
	t.Run("quota", func(t *testing.T) { testDockerBusQuota(t, coreNC) })
}

func testCollectorIsolation(t *testing.T, url string, users map[string]store.NATSUser) {
	raw, _ := connectModuleNATS(t, url, "archive", users["archive"])
	methods := []string{"rpc.raw.v1.sources.check", "rpc.raw.v1.receipts.get"}
	for _, method := range methods {
		if _, err := raw.QueueSubscribe(method+"._from.*", "raw.v1", func(msg *nats.Msg) {
			_ = msg.Respond([]byte(msg.Subject))
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := raw.FlushTimeout(2 * time.Second); err != nil {
		t.Fatal(err)
	}
	js, err := raw.JetStream()
	if err != nil {
		t.Fatal(err)
	}
	consumer := manifest.ConsumerName("archive", "raw.record.v1")
	records, err := js.PullSubscribe("evt.raw.record.v1.*", consumer, nats.Bind("RAW_RECORD_V1", consumer))
	if err != nil {
		t.Fatal(err)
	}
	for self, other := range map[string]string{"first": "second", "second": "first"} {
		nc, tr := connectModuleNATS(t, url, self, users[self])
		event := manifest.EventSubject("raw.record.v1", self)
		if err := nc.Publish(event, []byte("{}")); err != nil {
			t.Fatal(err)
		}
		msgs, err := records.Fetch(1, nats.MaxWait(2*time.Second))
		if err != nil || len(msgs) != 1 || msgs[0].Subject != event {
			t.Fatalf("archive did not receive %s: %v", event, err)
		}
		if err := msgs[0].AckSync(); err != nil {
			t.Fatal(err)
		}
		deny := func(subject string) {
			t.Helper()
			expectPermViolation(t, nc, tr, self+" publish "+subject, func() error {
				return nc.Publish(subject, []byte("{}"))
			})
		}
		for _, method := range methods {
			own := method + "._from." + self
			if reply, err := nc.Request(own, nil, 2*time.Second); err != nil || string(reply.Data) != own {
				t.Fatalf("%s request failed: %v", own, err)
			}
			deny(method + "._from." + other)
			deny(method)
			deny(method + ".archive")
		}
		deny("rpc.raw.v1.records.get")
		deny("_INBOX." + other + ".reply")
		deny("evt.raw.record.v1." + other)
		deny("$JS.API.CONSUMER.MSG.NEXT.RAW_RECORD_V1.archive--raw-record-v1")
		deny("$JS.API.STREAM.MSG.GET.RAW_RECORD_V1")
		expectPermViolation(t, nc, tr, self+" read records", func() error {
			_, err := nc.SubscribeSync("evt.raw.record.v1." + other)
			return err
		})
	}
}

type connectedBus struct {
	fakeBus
	nc *nats.Conn
}

func (b *connectedBus) Core() (*nats.Conn, error) { return b.nc, nil }

func testDockerBusQuota(t *testing.T, nc *nats.Conn) {
	ctx := t.Context()
	m, _, _, st, mod := setupManager(t, "many", "storage: {inbox: true}\n")
	m.bus = &connectedBus{nc: nc}
	m.busUsage = m.readBusUsage
	usage, err := m.readBusUsage(ctx)
	// Dead letters, two inboxes (B and archive), demo events and raw records.
	if err != nil || len(usage.existing) != 5 || len(usage.existing["OBJ_in-b"]) == 0 || usage.reserved != (256+2*256+64+1024)<<20 {
		t.Fatalf("live usage = %+v, %v", usage, err)
	}
	js, err := nc.JetStream(nats.Context(ctx))
	if err != nil {
		t.Fatal(err)
	}
	// Keep an older version's reservation. Leave room for the gate and one
	// byte less than the requested inbox, without writing any messages.
	left := int64(natsconf.FileStoreBytes) - usage.reserved - natsconf.AuditBytes - natsconf.InboxBytes + 1
	if _, err := js.AddStream(&nats.StreamConfig{
		Name: "PREVIOUS_VERSION", Subjects: []string{"old.event"}, Storage: nats.FileStorage, MaxBytes: left,
	}); err != nil {
		t.Fatal(err)
	}
	req := InstallRequest{Module: mod.ID, Version: mod.Version, Name: "demo", RightsSHA256: manifest.RightsHash(manifest.Consent(mod))}
	if _, err := m.Install(ctx, req); !errors.Is(err, ErrJetStreamQuota) || !strings.Contains(err.Error(), "не хватает 1 МиБ") {
		t.Fatalf("expected synchronous rejection, got %v", err)
	}
	if rows, err := st.Instances(ctx); err != nil || len(rows) != 0 {
		t.Fatalf("unexpected instances: %v, %v", rows, err)
	}
	if info, err := js.AccountInfo(); err != nil || info.Streams != 6 {
		t.Fatalf("unexpected streams: %+v, %v", info, err)
	}
	if err := cleanupInstanceBus(ctx, nc, "b", nil); err != nil {
		t.Fatal(err)
	}
	release, err := m.reserveBus(ctx, req.Name, mod)
	if err != nil {
		t.Fatalf("after deleting B's bucket: %v", err)
	}
	release()
}

type dockerPG struct {
	host string
	pass string
}

func (p dockerPG) Host() string { return p.host }

func (p dockerPG) Connect(ctx context.Context, database string) (*pgx.Conn, error) {
	dsn := fmt.Sprintf("postgres://postgres:%s@%s:5432/%s?sslmode=disable&connect_timeout=5", p.pass, p.host, database)
	return pgx.Connect(ctx, dsn)
}

func TestDockerPostgresIsolation(t *testing.T) {
	d := dockerClient(t)
	ctx := context.Background()
	ensureDockerImage(t, ctx, d, system.PostgresImage.Ref())

	pwBytes, err := generateDBPassword()
	if err != nil {
		t.Fatal(err)
	}
	adminPass := string(pwBytes)

	cname := "alterme-inst-pgtest"
	_ = d.ContainerRemove(ctx, cname, true)
	t.Cleanup(func() { _ = d.ContainerRemove(context.Background(), cname, true) })
	_, err = d.ContainerCreate(ctx, cname, container.CreateRequest{
		Config: &container.Config{
			Image: system.PostgresImage.Ref(),
			Env:   []string{"POSTGRES_PASSWORD=" + adminPass},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.ContainerStart(ctx, cname); err != nil {
		t.Fatal(err)
	}
	info, err := d.ContainerInspect(ctx, cname)
	if err != nil {
		t.Fatal(err)
	}
	ep := info.NetworkSettings.Networks["bridge"]
	if ep == nil || !ep.IPAddress.IsValid() {
		t.Fatalf("no bridge ip: %+v", info.NetworkSettings.Networks)
	}
	pg := dockerPG{host: ep.IPAddress.String(), pass: adminPass}
	for i := 0; i < 60; i++ {
		c, err := pg.Connect(ctx, "postgres")
		if err == nil {
			_ = c.Close(ctx)
			break
		}
		if i == 59 {
			t.Fatalf("postgres not ready: %v", err)
		}
		time.Sleep(500 * time.Millisecond)
	}

	passA, _ := generateDBPassword()
	passB, _ := generateDBPassword()
	if err := ensureDatabase(ctx, pg, "mod-a", string(passA)); err != nil {
		t.Fatal(err)
	}
	if err := ensureDatabase(ctx, pg, "mod-b", string(passB)); err != nil {
		t.Fatal(err)
	}

	dsnA := fmt.Sprintf("postgres://mod_mod_a:%s@%s:5432/mod_mod_a?sslmode=disable", string(passA), pg.host)
	connA, err := pgx.Connect(ctx, dsnA)
	if err != nil {
		t.Fatalf("mod_mod_a connect own db: %v", err)
	}
	defer func() { _ = connA.Close(context.Background()) }()

	var extCount int
	if err := connA.QueryRow(ctx, "SELECT COUNT(*) FROM pg_extension WHERE extname IN ('vector', 'pg_trgm')").Scan(&extCount); err != nil || extCount != 2 {
		t.Fatalf("extensions: %d %v", extCount, err)
	}
	if _, err := connA.Exec(ctx, "CREATE DATABASE evil"); err == nil {
		t.Fatal("module role created database")
	}

	dsnAB := fmt.Sprintf("postgres://mod_mod_a:%s@%s:5432/mod_mod_b?sslmode=disable", string(passA), pg.host)
	if c, err := pgx.Connect(ctx, dsnAB); err == nil {
		_ = c.Close(ctx)
		t.Fatal("mod_a connected to mod_b database")
	}

	if err := dropDatabase(ctx, pg, "mod-a"); err != nil {
		t.Fatal(err)
	}
}

func TestDockerSandboxAndNetwork(t *testing.T) {
	d := dockerClient(t)
	ctx := context.Background()
	ensureDockerImage(t, ctx, d, system.PostgresImage.Ref())

	br, err := d.NetworkInspect(ctx, "bridge")
	if err != nil || br.IPAM.Config == nil || len(br.IPAM.Config) == 0 || !br.IPAM.Config[0].Gateway.IsValid() {
		t.Fatalf("inspect bridge gateway: %+v %v", br, err)
	}
	gwIP := br.IPAM.Config[0].Gateway.String()

	ln, err := net.Listen("tcp", "0.0.0.0:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	port := ln.Addr().(*net.TCPAddr).Port
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			_ = c.Close()
		}
	}()

	netInt := "alterme-inst-sandtest"
	netExt := "alterme-inst-sandtest-internet"
	_ = d.NetworkCreate(ctx, network.CreateRequest{Name: netInt, Driver: "bridge", Internal: true})
	_ = d.NetworkCreate(ctx, network.CreateRequest{Name: netExt, Driver: "bridge", Internal: false})
	t.Cleanup(func() {
		sock := os.Getenv("DOCKER_SOCKET")
		if sock == "" {
			sock = "/var/run/docker.sock"
		}
		hc := &http.Client{Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				var nd net.Dialer
				return nd.DialContext(ctx, "unix", sock)
			},
		}}
		for _, n := range []string{netInt, netExt} {
			req, _ := http.NewRequest(http.MethodDelete, "http://docker/v"+docker.APIVersion+"/networks/"+n, nil)
			if resp, err := hc.Do(req); err == nil {
				_ = resp.Body.Close()
			}
		}
	})

	runBox := func(name string, withInternet bool, cmd string) int64 {
		_ = d.ContainerRemove(ctx, name, true)
		t.Cleanup(func() { _ = d.ContainerRemove(context.Background(), name, true) })
		pids := int64(256)
		_, err := d.ContainerCreate(ctx, name, container.CreateRequest{
			Config: &container.Config{
				Image:      system.PostgresImage.Ref(),
				User:       "999:999",
				Entrypoint: []string{"bash", "-c", cmd},
			},
			HostConfig: &container.HostConfig{
				NetworkMode:    container.NetworkMode(netInt),
				ReadonlyRootfs: true,
				Tmpfs:          map[string]string{"/tmp": "size=64m,mode=1777"},
				CapDrop:        []string{"ALL"},
				SecurityOpt:    []string{"no-new-privileges"},
				Resources:      container.Resources{Memory: 128 << 20, NanoCPUs: 500_000_000, PidsLimit: &pids},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		if withInternet {
			if err := d.NetworkConnect(ctx, netExt, name); err != nil {
				t.Fatal(err)
			}
		}
		if err := d.ContainerStart(ctx, name); err != nil {
			t.Fatal(err)
		}
		code, err := d.ContainerWait(ctx, name)
		if err != nil {
			t.Fatal(err)
		}
		return code
	}

	// Non-root, read-only rootfs, writable /tmp, no external TCP without internet network.
	scriptNoNet := fmt.Sprintf(
		`[ "$(id -u)" = 999 ] && ! touch /ro-fail 2>/dev/null && touch /tmp/ok && ! timeout 2 bash -c 'exec 3<>/dev/tcp/%s/%d' 2>/dev/null`,
		gwIP, port,
	)
	if code := runBox("alterme-inst-sand-off", false, scriptNoNet); code != 0 {
		t.Fatalf("sandbox without internet failed with exit %d (gw=%s port=%d)", code, gwIP, port)
	}

	// With internet network, external TCP succeeds.
	scriptWithNet := fmt.Sprintf(`timeout 3 bash -c 'exec 3<>/dev/tcp/%s/%d'`, gwIP, port)
	if code := runBox("alterme-inst-sand-on", true, scriptWithNet); code != 0 {
		t.Fatalf("sandbox with internet failed with exit %d (gw=%s port=%d)", code, gwIP, port)
	}
	_ = strings.TrimSpace("")
}
