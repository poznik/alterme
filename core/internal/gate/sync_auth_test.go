package gate

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nkeys"
)

func TestCoreSyncRequiresTrustedSignature(t *testing.T) {
	svc, now := openTestService(t)
	ctx := context.Background()
	core, err := nkeys.CreateUser()
	if err != nil {
		t.Fatal(err)
	}
	defer core.Wipe()
	public, err := core.PublicKey()
	if err != nil {
		t.Fatal(err)
	}
	svc.corePublicKey, err = publicUserKey(public)
	if err != nil {
		t.Fatal(err)
	}

	msg := nats.NewMsg("rpc.gate.v1.admin.sync-instances")
	msg.Reply = "_INBOX.core.example"
	msg.Header.Set("ce-specversion", "1.0")
	msg.Header.Set("ce-type", "gate.admin.sync-instances.v1")
	msg.Header.Set("ce-id", "test-sync")
	msg.Header.Set("ce-source", "alterme://core")
	msg.Header.Set("ce-time", now.Format(time.RFC3339Nano))
	const instance = "assistant"
	key := fixtureUserNKey(t, 0x43)
	msg.Data, _ = json.Marshal(map[string][]InstanceInfo{
		"instances": {{Name: instance, DataAccess: "pass", NKey: key}},
	})
	handler := svc.wrapRPC(ctx, "admin.sync-instances", svc.handleAdminSync)
	handler(msg)
	if _, err := svc.store.Instance(ctx, instance); !errors.Is(err, ErrNotFound) {
		t.Fatal("unsigned snapshot changed the cache")
	}
	other, err := nkeys.CreateUser()
	if err != nil {
		t.Fatal(err)
	}
	defer other.Wipe()
	if err := SignCoreSyncMessage(msg, "", other.Sign); err != nil {
		t.Fatal(err)
	}
	handler(msg)
	if _, err := svc.store.Instance(ctx, instance); !errors.Is(err, ErrNotFound) {
		t.Fatal("snapshot signed by a module changed the cache")
	}
	if err := SignCoreSyncMessage(msg, "", core.Sign); err != nil {
		t.Fatal(err)
	}
	handler(msg)
	requireKey := func() {
		t.Helper()
		if got, err := svc.store.Instance(ctx, instance); err != nil || got.NKey != key {
			t.Fatalf("cached public key changed: %v", err)
		}
	}
	requireKey()

	msg.Data = []byte(`{"instances":[]}`)
	handler(msg)
	requireKey()

	if err := SignCoreSyncMessage(msg, "", core.Sign); err != nil {
		t.Fatal(err)
	}
	msg.Subject += ".gate"
	handler(msg)
	requireKey()
	msg.Subject = "rpc.gate.v1.admin.sync-instances"

	*now = now.Add(time.Minute)
	handler(msg)
	requireKey()

	msg.Header.Set("ce-time", now.Format(time.RFC3339Nano))
	msg.Data = []byte(`{"instances":[{"name":"assistant","data_access":"pass","nkey":"not-a-public-key"}]}`)
	if err := SignCoreSyncMessage(msg, "", core.Sign); err != nil {
		t.Fatal(err)
	}
	handler(msg)
	requireKey()

	msg.Subject = "_INBOX.gate.example"
	msg.Header.Set("ce-type", "core.instances.list.reply.v1")
	msg.Header.Set("alter-status", "ok")
	if err := SignCoreSyncMessage(msg, "request-one", core.Sign); err != nil {
		t.Fatal(err)
	}
	if !svc.verifyCoreSyncMessage(msg, "request-one") || svc.verifyCoreSyncMessage(msg, "request-two") || svc.verifyCoreSyncMessage(msg, "") {
		t.Fatal("snapshot reply is not bound to the originating request")
	}

	if err := svc.store.SyncInstances(ctx, []InstanceInfo{
		{Name: "summary", DataAccess: "service", NKey: fixtureUserNKey(t, 0x44)},
	}, *now); err != nil {
		t.Fatal(err)
	}
	msg.Subject = "rpc.gate.v1.admin.service-set"
	msg.Header.Set("ce-type", "gate.admin.service-set.v1")
	msg.Header.Del("alter-status")
	msg.Data = []byte(`{"instance":"summary","spheres":["work"]}`)
	serviceSet := svc.wrapRPC(ctx, "admin.service-set", svc.handleAdminServiceSet)
	serviceSet(msg)
	if spheres, err := svc.store.ServiceSpheres(ctx, "summary"); err != nil || len(spheres) != 0 {
		t.Fatal("service-set accepted a signature from a different operation")
	}
	if err := SignCoreSyncMessage(msg, "", core.Sign); err != nil {
		t.Fatal(err)
	}
	serviceSet(msg)
	if spheres, err := svc.store.ServiceSpheres(ctx, "summary"); err != nil || len(spheres) != 1 || spheres[0] != "work" {
		t.Fatalf("signed service-set did not apply: %v %v", spheres, err)
	}
}
