package instances

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/nats-io/nats.go"

	"github.com/poznik/alterme/core/internal/manifest"
	"github.com/poznik/alterme/core/internal/store"
	"github.com/poznik/alterme/core/internal/system"
)

const toolsSubject = "rpc.core.v1.tools.list"

type listedTool struct {
	Instance    string          `json:"instance"`
	Name        string          `json:"name"`
	Kind        string          `json:"kind"`
	Description string          `json:"description"`
	Input       json.RawMessage `json:"input"`
}

func (m *Manager) handleToolsList(msg *nats.Msg) {
	caller, ok := strings.CutPrefix(msg.Header.Get("ce-source"), "alterme://")
	if !ok || manifest.ValidInstanceName(caller) != nil || !strings.HasPrefix(msg.Reply, "_INBOX."+caller+".") {
		return
	}
	ctx := context.Background()
	rows, err := m.store.Instances(ctx)
	if err != nil {
		m.replyBus(ctx, msg, "internal", map[string]string{"code": "internal", "message": "Реестр инструментов недоступен"})
		return
	}
	tools, status := snapshotTools(caller, rows, m.sup.Status)
	if status == "denied" {
		m.replyBus(ctx, msg, "denied", map[string]string{"code": "denied", "message": "Доступ к реестру не разрешён"})
		return
	}
	var body map[string]any
	if json.Unmarshal(msg.Data, &body) != nil || body == nil || len(body) != 0 {
		m.replyBus(ctx, msg, "bad_request", map[string]string{"code": "bad_request", "message": "Ожидается пустой объект"})
		return
	}
	if status == "unavailable" {
		m.replyBus(ctx, msg, status, map[string]string{"code": status, "message": "Ядро проверяет состояние сырья"})
		return
	}
	m.replyBus(ctx, msg, "ok", map[string]any{"tools": tools})
}

func snapshotTools(caller string, rows []store.Instance, status func(string) (system.Status, bool)) ([]listedTool, string) {
	out := []listedTool{}
	allowed := false
	pending := false
	for _, row := range rows {
		if row.Name != caller && row.Module != "raw" {
			continue
		}
		if row.Phase != store.PhaseReady || row.Desired != store.DesiredRunning || row.Op != "" {
			continue
		}
		mod, err := manifest.Parse(row.Manifest)
		if err != nil || row.ConsentedAt.IsZero() || manifest.RightsHash(manifest.Consent(mod)) != row.RightsSHA256 {
			continue
		}
		if row.Name == caller {
			allowed = mod.CanListTools()
		}
		tools := mod.ReadTools()
		if len(tools) == 0 {
			continue
		}
		// On core restart a live module remains "starting" until its next heartbeat.
		// Do not overwrite the assistant's last registry with a provisional empty list.
		st, ok := status(componentName(row.Name))
		if !ok || st.State == system.StateStarting {
			pending = true
			continue
		}
		if st.State != system.StateRunning {
			continue
		}
		for _, t := range tools {
			out = append(out, listedTool{row.Name, t.Name, t.Kind, t.Description, t.Input})
		}
	}
	if !allowed {
		return nil, "denied"
	}
	if pending {
		return nil, "unavailable"
	}
	return out, "ok"
}
