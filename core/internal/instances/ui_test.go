package instances

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/poznik/alterme/core/internal/manifest"
)

func TestInstanceUIProxyKeyAndRoutes(t *testing.T) {
	m, d, _, st, mod := setupManager(t, "many", `
ui:
  port: 8081
  pages:
    - {path: /, title: Главная}
    - {path: /status/, title: Состояние}
config:
  type: object
  properties:
    title: {type: string}
secrets:
  - {key: signing_key, title: Ключ}
`)
	ctx := context.Background()
	rights := manifest.RightsHash(manifest.Consent(mod))
	for _, name := range []string{"demo", "demo-2"} {
		if _, err := m.Install(ctx, InstallRequest{
			Module: mod.ID, Version: mod.Version, Name: name, RightsSHA256: rights,
			Secrets: map[string]string{"signing_key": "test-key"},
		}); err != nil {
			t.Fatal(err)
		}
		m.Wait()
	}
	keyPath := filepath.Join(InstanceDir(m.instancesDir, "demo"), "proxy.key")
	key, err := os.ReadFile(keyPath)
	if err != nil || len(key) != proxyKeySize {
		t.Fatalf("read binary key: length=%d err=%v", len(key), err)
	}
	if info, err := os.Stat(keyPath); err != nil || info.Mode().Perm() != 0o444 {
		t.Fatalf("proxy key is not read-only: %v %v", info, err)
	}
	otherKey, err := os.ReadFile(filepath.Join(InstanceDir(m.instancesDir, "demo-2"), "proxy.key"))
	if err != nil || len(otherKey) != proxyKeySize || bytes.Equal(key, otherKey) {
		t.Fatal("proxy key is not unique to the installed instance")
	}
	d.mu.Lock()
	mounts := d.containers["alterme-mod-demo"].HostConfig.Mounts
	d.mu.Unlock()
	if len(mounts) != 1 || mounts[0].Target != "/run/alterme" || !mounts[0].ReadOnly ||
		mounts[0].VolumeOptions.Subpath != "demo" {
		t.Fatalf("proxy key is not confined to the instance subpath: %+v", mounts)
	}

	tgt, err := m.ResolveUI(ctx, "demo")
	if err != nil || tgt == nil || tgt.URL.String() != "http://alterme-mod-demo:8081" ||
		!bytes.Equal(tgt.Key, key) || !reflect.DeepEqual(tgt.Pages, mod.UI.Pages) {
		t.Fatal("unexpected signed UI target")
	}
	detail, err := m.Get(ctx, "demo")
	if want := []manifest.UIPage{{Path: "/ui/demo/", Title: "Главная"}, {Path: "/ui/demo/status/", Title: "Состояние"}}; err != nil ||
		!reflect.DeepEqual(detail.UIPages, want) {
		t.Fatalf("instance API did not get declared UI paths: %v %v", detail.UIPages, err)
	}
	wire, err := json.Marshal(detail)
	if err != nil || !bytes.Contains(wire, []byte(`"ui_pages":`)) || bytes.Contains(wire, []byte("proxy_key")) ||
		bytes.Contains(wire, []byte("test-key")) {
		t.Fatal("instance detail JSON must expose page links and keep credentials private")
	}

	if _, err := m.UpdateConfig(ctx, "demo", map[string]any{"title": "Блокнот"}); err != nil {
		t.Fatal(err)
	}
	if err := m.UpdateSecrets(ctx, "demo", map[string]string{"signing_key": "another-test-key"}); err != nil {
		t.Fatal(err)
	}
	if err := m.StopInstance(ctx, "demo"); err != nil {
		t.Fatal(err)
	}
	if tgt, err := m.ResolveUI(ctx, "demo"); err != nil || tgt != nil {
		t.Fatal("UI of stopped instance is reachable")
	}
	if detail, err := m.Get(ctx, "demo"); err != nil || len(detail.UIPages) != 0 {
		t.Fatalf("stopped instance still has UI links: %v %v", detail.UIPages, err)
	}
	if err := m.StartInstance(ctx, "demo"); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(keyPath); err != nil || !bytes.Equal(got, key) {
		t.Fatal("config update, secret update or restart changed the proxy key")
	}

	// Recreate the runtime file from the persisted instance state.
	if err := os.Remove(keyPath); err != nil {
		t.Fatal(err)
	}
	m.recover(ctx)
	if got, err := os.ReadFile(keyPath); err != nil || !bytes.Equal(got, key) {
		t.Fatal("runtime recovery did not restore the proxy key")
	}
	got, err := st.EnsureInstanceProxyKey(ctx, "demo", newProxyKey())
	if err != nil || !bytes.Equal(got, key) {
		t.Fatal("attempt to initialize an existing proxy key rotated it")
	}
}
