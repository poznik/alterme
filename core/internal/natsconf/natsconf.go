// Package natsconf keeps the bus users of the core and renders the NATS
// configuration file from them. Users are nkey pairs: the file holds only
// public keys, the seeds stay in the core database. A changed file is applied
// by a reload request through the system account.
package natsconf

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nkeys"

	"github.com/poznik/alterme/core/internal/manifest"
	"github.com/poznik/alterme/core/internal/store"
)

// Accounts of the bus.
const (
	AccountSys = "SYS"
	AccountApp = "ALTERME"
)

// Users of the core and system services.
const (
	UserCore = "core"
	UserSys  = "core-sys"
	UserGate = "gate"
)

// FileName is the configuration file in the shared directory.
const FileName = "nats.conf"

// Store is what natsconf needs of the core database.
type Store interface {
	NATSUsers(ctx context.Context) ([]store.NATSUser, error)
	PutNATSUser(ctx context.Context, u store.NATSUser) error
}

var coreUsers = []struct{ name, account string }{
	{UserCore, AccountApp},
	{UserSys, AccountSys},
	{UserGate, AccountApp},
}

// NewUser makes a fresh key pair for a user.
func NewUser(name, account string, now time.Time) (store.NATSUser, error) {
	kp, err := nkeys.CreateUser()
	if err != nil {
		return store.NATSUser{}, err
	}
	pub, err := kp.PublicKey()
	if err != nil {
		return store.NATSUser{}, err
	}
	seed, err := kp.Seed()
	if err != nil {
		return store.NATSUser{}, err
	}
	return store.NATSUser{Name: name, Account: account, PublicKey: pub, Seed: seed, CreatedAt: now}, nil
}

// EnsureUsers creates the users of the core that are missing and returns all.
func EnsureUsers(ctx context.Context, st Store, now time.Time) ([]store.NATSUser, error) {
	users, err := st.NATSUsers(ctx)
	if err != nil {
		return nil, err
	}
	have := map[string]bool{}
	for _, u := range users {
		have[u.Name] = true
	}
	added := false
	for _, cu := range coreUsers {
		if have[cu.name] {
			continue
		}
		u, err := NewUser(cu.name, cu.account, now)
		if err != nil {
			return nil, err
		}
		if err := st.PutNATSUser(ctx, u); err != nil {
			return nil, err
		}
		added = true
	}
	if !added {
		return users, nil
	}
	return st.NATSUsers(ctx)
}

// Rotate gives a user a new key pair. The old key stops working once the
// rendered file is reloaded.
func Rotate(ctx context.Context, st Store, name string, now time.Time) (store.NATSUser, error) {
	users, err := st.NATSUsers(ctx)
	if err != nil {
		return store.NATSUser{}, err
	}
	for _, u := range users {
		if u.Name != name {
			continue
		}
		nu, err := NewUser(u.Name, u.Account, now)
		if err != nil {
			return store.NATSUser{}, err
		}
		return nu, st.PutNATSUser(ctx, nu)
	}
	return store.NATSUser{}, fmt.Errorf("natsconf: no user %q", name)
}

// User finds a user by name.
func User(users []store.NATSUser, name string) (store.NATSUser, bool) {
	for _, u := range users {
		if u.Name == name {
			return u, true
		}
	}
	return store.NATSUser{}, false
}

// ModulePrefix starts the name of every module user: mod:<instance>.
const ModulePrefix = "mod:"

// ModuleUser is the bus user name of an instance.
func ModuleUser(instance string) string { return ModulePrefix + instance }

// permissionsOf returns what a user may do. A module user without rights in
// perms may do nothing.
func permissionsOf(u store.NATSUser, perms map[string]manifest.Permissions) manifest.Permissions {
	switch {
	case u.Name == UserSys:
		return manifest.Permissions{Publish: []string{"$SYS.REQ.>"}, Subscribe: []string{"_INBOX.>"}}
	case u.Name == UserCore:
		return manifest.Permissions{Publish: []string{">"}, Subscribe: []string{">"}}
	case u.Name == UserGate:
		if p, ok := perms[UserGate]; ok {
			return p
		}
		return manifest.GatePermissions(nil)
	default:
		return perms[u.Name]
	}
}

// Settings of the server that are not users.
type Settings struct {
	MaxMemoryStore string // JetStream memory store, e.g. 64MB
	MaxFileStore   string // JetStream file store, e.g. 10GB
}

// DefaultSettings are the limits until the operator can change them.
var DefaultSettings = Settings{MaxMemoryStore: "64MB", MaxFileStore: fmt.Sprintf("%dGB", FileStoreBytes>>30)}

// allowList allows the subjects given; none denies everything: an empty
// allow list in NATS would not restrict at all.
func allowList(items []string) string {
	if len(items) == 0 {
		return `{deny: [">"]}`
	}
	return "{allow: " + quoteList(items) + "}"
}

func responses(allow bool) string {
	if !allow {
		return ""
	}
	return ", allow_responses: true"
}

// quoteList writes ["a", "b"]; json.Marshal would escape ">" as \u003e.
func quoteList(items []string) string {
	q := make([]string, len(items))
	for i, it := range items {
		q[i] = strconv.Quote(it)
	}
	return "[" + strings.Join(q, ", ") + "]"
}

// Render returns the configuration file for the users. The same users give
// the same bytes.
func Render(users []store.NATSUser, s Settings, perms map[string]manifest.Permissions) []byte {
	sorted := append([]store.NATSUser(nil), users...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Name < sorted[j].Name })

	var b bytes.Buffer
	b.WriteString("# Generated by the AlterMe core from its database. Edits are overwritten.\n")
	b.WriteString("server_name: alterme\n")
	b.WriteString("listen: 0.0.0.0:4222\n")
	// Bus messages are up to 256 KB; the rest is room for headers.
	b.WriteString("max_payload: 1MB\n")
	fmt.Fprintf(&b, "jetstream {\n  store_dir: \"/data/jetstream\"\n  max_memory_store: %s\n  max_file_store: %s\n}\n",
		s.MaxMemoryStore, s.MaxFileStore)
	b.WriteString("accounts {\n")
	for _, acc := range []string{AccountSys, AccountApp} {
		fmt.Fprintf(&b, "  %s {\n", acc)
		if acc == AccountApp {
			b.WriteString("    jetstream: enabled\n")
		}
		b.WriteString("    users: [\n")
		for _, u := range sorted {
			if u.Account != acc {
				continue
			}
			p := permissionsOf(u, perms)
			fmt.Fprintf(&b, "      # %s\n      {nkey: %q, permissions: {publish: %s, subscribe: %s%s}}\n",
				u.Name, u.PublicKey, allowList(p.Publish), allowList(p.Subscribe), responses(p.AllowResponses))
		}
		b.WriteString("    ]\n  }\n")
	}
	b.WriteString("}\n")
	fmt.Fprintf(&b, "system_account: %s\n", AccountSys)
	return b.Bytes()
}

// Write puts data into dir/nats.conf atomically and reports whether the file
// changed. Readers see either the old file or the new one.
func Write(dir string, data []byte) (bool, error) {
	path := filepath.Join(dir, FileName)
	if old, err := os.ReadFile(path); err == nil && bytes.Equal(old, data) {
		return false, nil
	}
	tmp, err := os.CreateTemp(dir, ".nats.conf-*")
	if err != nil {
		return false, fmt.Errorf("natsconf: write: %w", err)
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return false, fmt.Errorf("natsconf: write: %w", err)
	}
	if err := tmp.Chmod(0o644); err != nil {
		_ = tmp.Close()
		return false, fmt.Errorf("natsconf: write: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return false, fmt.Errorf("natsconf: write: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return false, fmt.Errorf("natsconf: write: %w", err)
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return false, fmt.Errorf("natsconf: write: %w", err)
	}
	return true, nil
}

// Connect opens a connection as a user. It returns at once and keeps trying
// in the background while the server is down.
func Connect(url string, u store.NATSUser, name string) (*nats.Conn, error) {
	kp, err := nkeys.FromSeed(u.Seed)
	if err != nil {
		return nil, fmt.Errorf("natsconf: seed of %s: %w", u.Name, err)
	}
	opts := []nats.Option{nats.Name(name)}
	switch u.Name {
	case UserCore:
		// Modules answer the core on _INBOX.core; "core" is no instance name.
		opts = append(opts, nats.CustomInboxPrefix("_INBOX.core"))
	case UserGate:
		opts = append(opts, nats.CustomInboxPrefix("_INBOX.gate"))
	}
	return nats.Connect(url, append(opts,
		nats.Nkey(u.PublicKey, kp.Sign),
		nats.RetryOnFailedConnect(true),
		nats.MaxReconnects(-1),
		nats.ReconnectWait(2*time.Second),
		nats.Timeout(5*time.Second),
	)...)
}

// apiResponse is the answer of a $SYS.REQ.SERVER request.
type apiResponse struct {
	Server struct {
		ID string `json:"id"`
	} `json:"server"`
	Data  json.RawMessage `json:"data"`
	Error *struct {
		Code        int    `json:"code"`
		Description string `json:"description"`
	} `json:"error"`
}

func sysRequest(ctx context.Context, nc *nats.Conn, subject string, body []byte) (apiResponse, error) {
	var r apiResponse
	msg, err := nc.RequestWithContext(ctx, subject, body)
	if err != nil {
		return r, fmt.Errorf("natsconf: %s: %w", subject, err)
	}
	if err := json.Unmarshal(msg.Data, &r); err != nil {
		return r, fmt.Errorf("natsconf: %s: %w", subject, err)
	}
	if r.Error != nil {
		return r, fmt.Errorf("natsconf: %s: %d %s", subject, r.Error.Code, r.Error.Description)
	}
	return r, nil
}

// Reload asks the server to read its configuration file again. nc is a
// connection of the system account.
func Reload(ctx context.Context, nc *nats.Conn) error {
	varz, err := sysRequest(ctx, nc, "$SYS.REQ.SERVER.PING.VARZ", nil)
	if err != nil {
		return err
	}
	if varz.Server.ID == "" {
		return errors.New("natsconf: server id unknown")
	}
	_, err = sysRequest(ctx, nc, "$SYS.REQ.SERVER."+varz.Server.ID+".RELOAD", nil)
	return err
}

// Healthz asks the server whether it and JetStream are healthy. nc is a
// connection of the system account.
func Healthz(ctx context.Context, nc *nats.Conn) error {
	r, err := sysRequest(ctx, nc, "$SYS.REQ.SERVER.PING.HEALTHZ", []byte(`{"js-enabled-only":true}`))
	if err != nil {
		return err
	}
	var h struct {
		Status string `json:"status"`
		Error  string `json:"error"`
	}
	if err := json.Unmarshal(r.Data, &h); err != nil {
		return fmt.Errorf("natsconf: healthz: %w", err)
	}
	if h.Status != "ok" {
		return fmt.Errorf("natsconf: healthz: %s %s", h.Status, h.Error)
	}
	return nil
}
